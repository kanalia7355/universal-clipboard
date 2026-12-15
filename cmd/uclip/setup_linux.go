package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	"github.com/narasaka/universal-clipboard/internal/android"
	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/iphone"
)

func setupFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "iphone", Usage: "also set up iPhone sync (requires an unlocked iPhone via USB)"},
		&cli.BoolFlag{Name: "android", Usage: "also set up Android sync (connect by USB with USB debugging enabled)"},
		&cli.BoolFlag{Name: "wifi", Usage: "allow Wi-Fi as well as USB with --iphone or --android"},
		&cli.BoolFlag{Name: "reuse", Usage: "update --iphone or --android using the saved pairing without connecting a phone"},
		&cli.StringFlag{Name: "relay", Usage: "set up only the relay at host:port (e.g. :8377)"},
	}
}

const sessionStartupURL = "https://github.com/narasaka/universal-clipboard/blob/main/docs/ubuntu-fedora.md#session-startup"

func runSetup(ctx context.Context, c *cli.Command) error {
	useIPhone, useAndroid := c.Bool("iphone"), c.Bool("android")
	wifi, reuse, relay := c.Bool("wifi"), c.Bool("reuse"), c.String("relay")
	hasPhone := useIPhone || useAndroid
	if c.NArg() != 0 || (useIPhone && useAndroid) || (!hasPhone && (wifi || reuse)) || (hasPhone && relay != "") {
		return fmt.Errorf("usage: uclip setup [--iphone | --android] [--wifi] [--reuse] | uclip setup --relay host:port")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("setup requires systemd user services: %w", err)
	}
	if relay != "" {
		if _, err := net.ResolveTCPAddr("tcp", relay); err != nil {
			return fmt.Errorf("relay address: %w", err)
		}
		if err := installUnit("uclip-relay", `[Unit]
Description=UClip encrypted clipboard relay
After=network-online.target

[Service]
ExecStart=:`+unitArg(bin)+" relay --listen "+unitArg(relay)+`
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`, false); err != nil {
			return err
		}
		setupComplete("Relay configured on "+relay+".", "Status  systemctl --user status uclip-relay")
		return nil
	}
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
		return fmt.Errorf("run uclip setup in your Wayland or X11 session")
	}
	backend, err := openClipboard(clipboard.Options{})
	if err != nil {
		return err
	}
	backend.Close()
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}
	if useIPhone && reuse {
		if _, err := savedPhone(); err != nil {
			return err
		}
	}
	if err := checkForeground(ctx, cfg.Port); err != nil {
		return err
	}

	if useIPhone {
		if err := setupIPhone(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	if useAndroid {
		if err := setupAndroid(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	// Inherit the user manager's current display and runtime environment.
	// Mutter creates a new XWayland authority file on every login.
	env := unitEnv("XDG_CONFIG_HOME", "TS_SOCKET")
	if _, err := loadAndroidPairing(); err == nil {
		env += unitEnv("ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_ADDRESS", "ANDROID_ADB_SERVER_PORT")
	}
	if err := installUnit("uclip", desktopUnit(bin, env), useIPhone); err != nil {
		return err
	}
	warnSharedPairing()
	// Xfce and standalone window managers can both leave this target
	// inactive. Only the former necessarily runs XDG autostart entries.
	if exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", "graphical-session.target").Run() != nil {
		fmt.Println("If your window manager skips XDG autostart, add UClip to your session startup. See", sessionStartupURL)
	}
	if !hasPhone {
		setupComplete("Desktop sync is running.", "Status  uclip status")
		return nil
	}
	if useIPhone && !cfg.IPhoneEnabled {
		setupComplete("iPhone sync is still paused.", "Resume  uclip start --iphone")
		return nil
	}
	if useAndroid && !cfg.AndroidEnabled {
		setupComplete("Android sync is still paused.", "Resume  uclip start --android")
		return nil
	}
	message := "Keep your phone connected by USB to sync."
	if useAndroid && reuse {
		p, err := loadAndroidPairing()
		if err != nil {
			return err
		}
		wifi = p.Address != ""
	}
	if wifi {
		message = "Keep both devices on the same network for Wi-Fi sync."
		if !reuse {
			message = "You can unplug your phone now. Keep both devices on the same network."
		}
	}
	setupComplete(message, "Status  uclip status", "Logs    journalctl --user -u uclip -f")
	return nil
}

func desktopUnit(bin, env string) string {
	// default.target also starts for SSH and lingering users, before any
	// display exists. Tie the service to the graphical login instead.
	return `[Unit]
Description=UClip desktop clipboard sync
After=graphical-session.target
PartOf=graphical-session.target
StartLimitIntervalSec=30s
StartLimitBurst=8

[Service]
Type=notify
ExecStart=:` + unitArg(bin) + ` up
Restart=always
RestartSec=3
TimeoutStopSec=8
` + env + `
[Install]
WantedBy=graphical-session.target
`
}

// Quote each systemd value and escape specifiers. ExecStart uses the ':'
// prefix so dollar signs in executable paths are literal as well.
func unitArg(value string) string {
	return strconv.Quote(strings.ReplaceAll(value, "%", "%%"))
}

func unitEnv(keys ...string) string {
	var env strings.Builder
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			fmt.Fprintln(&env, "Environment="+unitArg(key+"="+value))
		}
	}
	return env.String()
}

// A service restart cannot replace a foreground daemon on this port.
// Partial configs generate a different device ID on each load, so check
// for any UClip listener before changing settings or retiring a helper.
func checkForeground(ctx context.Context, port int) error {
	health := daemonHealth(ctx, fmt.Sprintf("127.0.0.1:%d", port))
	if health.DeviceID == "" {
		return nil
	}
	// The service can still be running on the old port after a config edit.
	if health.PID > 0 {
		pid, err := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=MainPID", "--value", "uclip.service").Output()
		if err == nil && strings.TrimSpace(string(pid)) == strconv.Itoa(health.PID) {
			return nil
		}
	} else if exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", "uclip.service").Run() == nil {
		// Older daemons don't report a PID. Allow setup to upgrade them.
		return nil
	}
	return errors.New("stop the foreground uclip up with Ctrl+C before changing sync settings")
}

func checkService() error {
	state, err := exec.Command("systemctl", "--user", "show", "--property=LoadState", "--value", "uclip.service").Output()
	if err != nil {
		return fmt.Errorf("check UClip user service: %w", err)
	}
	if strings.TrimSpace(string(state)) == "not-found" {
		return errNoService
	}

	return nil
}

func manageService(action string) error {
	if err := checkService(); err != nil {
		return err
	}
	// PartOf=uclip.service propagates stops to the iPhone helper, but starts
	// must explicitly include the helper when the user has enabled it.
	args := []string{"--user", action, "uclip.service"}
	if action == "start" && exec.Command("systemctl", "--user", "is-enabled", "--quiet", "uclip-iphone.service").Run() == nil {
		args = append(args, "uclip-iphone.service")
	}
	return runCommand("systemctl", args...)
}

const sessionAutostart = `[Desktop Entry]
Type=Application
Name=UClip
Exec=sh -c "if systemctl --user is-enabled --quiet uclip.service; then systemctl --user --no-block restart uclip.service; fi"
`

func installUnit(name, content string, explicitIPhone bool) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	file := name + ".service"
	if err := installFile(filepath.Join(dir, "systemd", "user", file), []byte(content)); err != nil {
		return err
	}
	enable := "enable"
	if name == "uclip" {
		// Replace the old default.target link. Xfce uses XDG autostart
		// without graphical-session.target. Restart even on the way back
		// to GNOME if the user manager kept the old X11 process alive.
		enable = "reenable"
		if err := installFile(filepath.Join(dir, "autostart", "uclip-session.desktop"), []byte(sessionAutostart)); err != nil {
			return err
		}
	}
	if err := runCommand("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := runCommand("systemctl", "--user", enable, "--quiet", file); err != nil {
		return err
	}
	// Keep the previous helper until the replacement unit is installed.
	if name == "uclip" {
		if err := removeIPhoneUnit(explicitIPhone); err != nil {
			return err
		}
	}
	err = runCommand("systemctl", "--user", "restart", file)
	if err != nil && name == "uclip" {
		return fmt.Errorf("%w. Check journalctl --user -u uclip and ensure your desktop exports its display settings to systemd. See %s", err, sessionStartupURL)
	}
	return err
}

func pairingPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "iphone.udid")
}

func savedPhone() (string, error) {
	data, err := os.ReadFile(pairingPath())
	id := strings.TrimSpace(string(data))
	if err != nil || !filepath.IsLocal(id) || strings.Contains(id, "/") || id == "." {
		return "", errors.New("no saved pairing: connect an unlocked iPhone via USB and omit --reuse")
	}
	return id, nil
}

// setupIPhone pairs the iPhone unless reusing a saved pairing. The daemon
// runs iPhone sync from then on, with the Wi-Fi choice saved here.
func setupIPhone(ctx context.Context, wifi, reuse bool) error {
	if !reuse {
		fmt.Println("Only pair with a computer you trust.")
		id, err := iphone.Pair(ctx, "", wifi)
		if errors.Is(err, iphone.ErrDeveloperMode) && term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprint(os.Stderr, "Press Enter when the same iPhone is unlocked and reconnected by USB. ")
			if _, readErr := bufio.NewReader(os.Stdin).ReadString('\n'); readErr == nil {
				id, err = iphone.Pair(ctx, id, wifi)
			}
		}
		if err != nil {
			return err
		}
		if err := installFile(pairingPath(), []byte(id+"\n")); err != nil {
			return err
		}
		fmt.Println("Paired iPhone.")
	}
	settings, err := json.Marshal(iphoneSettings{WiFi: wifi})
	if err != nil {
		return err
	}
	return installFile(iphoneSettingsPath(), append(settings, '\n'))
}

func addPlatformCommands(cmd *cli.Command) {
	up := cmd.Command("up")
	up.Flags = append(up.Flags, &cli.BoolFlag{Name: "external-iphone", Usage: "leave the iPhone bridge to a separate uclip iphone process"})
	cmd.Commands = append(cmd.Commands, &cli.Command{
		Name: "iphone", Usage: "Run the paired iPhone bridge in the foreground (use with uclip up --external-iphone)",
		Flags:  []cli.Flag{&cli.BoolFlag{Name: "wifi", Usage: "also discover the paired phone over Wi-Fi"}},
		Action: runIPhone,
		Commands: []*cli.Command{{
			Name: "disable-wifi", Usage: "Turn off wireless access on the paired iPhone via USB",
			Action: func(ctx context.Context, c *cli.Command) error {
				if c.NArg() != 0 {
					return errors.New("usage: uclip iphone disable-wifi")
				}
				id, err := savedPhone()
				if err != nil {
					return err
				}
				return iphone.DisableWifi(ctx, id)
			},
		}},
	})
}

func runIPhone(ctx context.Context, c *cli.Command) error {
	if c.NArg() != 0 {
		return errors.New("usage: uclip iphone [--wifi]")
	}
	id, err := savedPhone()
	if err != nil {
		return err
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}
	if !cfg.IPhoneEnabled {
		return errors.New("iPhone sync is paused. Run uclip start --iphone to resume")
	}
	return iphone.Run(ctx, id, c.Bool("wifi"), cfg.Port, cfg.MaxPayloadBytes())
}

// The old executable runs the upgrade, so also check the installed unit
// from the new CLI, even when the daemon cannot connect to the display.
func checkDisplayMigration() {
	dir, err := os.UserConfigDir()
	if err != nil {
		return
	}
	bin, err := os.Executable()
	if err != nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, "systemd", "user", "uclip.service"))
	if err == nil && strings.Contains(string(data), "\nExecStart=:"+unitArg(bin)+" up\n") {
		if migratedDesktopUnit(bin, string(data)) != "" {
			fmt.Println("UClip updates the old display settings at service startup. If sync is paused, run uclip start. If the update fails, run uclip setup in your desktop session.")
			return
		}
		warnPinnedDisplay(string(data))
	}
}

func warnPinnedDisplay(unit string) {
	if strings.Contains(unit, `Environment="DISPLAY=`) || strings.Contains(unit, `Environment="WAYLAND_DISPLAY=`) {
		fmt.Println("Run uclip setup once in your desktop session to update the service's display settings.")
	}
}

// Keep paused services stopped and leave other installations alone.
func restartUpgradedServices(bin string) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	args := []string{"--user", "try-restart"}
	otherPhone := false
	for _, unit := range []string{"uclip.service", "uclip-iphone.service", "uclip-relay.service"} {
		data, err := os.ReadFile(filepath.Join(dir, "systemd", "user", unit))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		content := string(data)
		if strings.Contains(content, "\nExecStart=:"+unitArg(bin)+" ") {
			if unit == "uclip.service" {
				migrated, err := migrateDesktopUnit(dir, bin, content, false)
				if err != nil {
					return fmt.Errorf("update desktop service: %w", err)
				}
				if !migrated {
					warnPinnedDisplay(content)
				}
			}
			args = append(args, unit)
		} else if unit == "uclip-iphone.service" {
			otherPhone = true
		}
	}
	if len(args) == 2 {
		return nil
	}
	if otherPhone && args[2] == "uclip.service" {
		// Otherwise PartOf=uclip.service also restarts the unrelated helper.
		args = append(args, "--job-mode=ignore-dependencies")
	}
	return runCommand("systemctl", args...)
}

// Update only the selected setting. Preserve other fields, including ones
// that this version of the CLI doesn't recognize.
func setPhoneSync(action string, useIPhone, useAndroid bool) error {
	if useIPhone {
		if hasLegacyIPhoneUnit() {
			return errors.New("run uclip setup --iphone --reuse (add --wifi if you use it) to migrate the separate iPhone service first")
		}
		if _, err := savedPhone(); err != nil {
			return errors.New("no paired iPhone. Run uclip setup --iphone")
		}
		if _, err := loadIPhoneSettings(); err != nil {
			return errors.New("missing or invalid iPhone settings. Run uclip setup --iphone --reuse (add --wifi if needed)")
		}
	}
	if useAndroid {
		if _, err := loadAndroidPairing(); err != nil {
			return errors.New("no paired Android phone. Run uclip setup --android")
		}
	}
	serviceErr := checkService()
	if serviceErr != nil && !errors.Is(serviceErr, errNoService) {
		return serviceErr
	}
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	if err := checkForeground(context.Background(), cfg.Port); err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return errors.New("expected a JSON object in config.json")
	}
	enable := action == "start"
	value := json.RawMessage(strconv.FormatBool(enable))
	var names, flags []string
	if useIPhone {
		fields["iphone_enabled"] = value
		names, flags = append(names, "iPhone"), append(flags, "--iphone")
	}
	if useAndroid {
		fields["android_enabled"] = value
		names, flags = append(names, "Android"), append(flags, "--android")
	}
	what := strings.Join(names, " and ") + " sync"
	data, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	if err := installFile(path, append(data, '\n')); err != nil {
		return err
	}
	if serviceErr != nil {
		fmt.Println("Saved " + what + " setting. Run uclip setup to start background sync.")
		return nil
	}
	restart := "try-restart"
	if enable {
		restart = "restart"
	}
	if err := runCommand("systemctl", "--user", restart, "uclip.service"); err != nil {
		return fmt.Errorf("saved phone settings, but could not apply them: %w", err)
	}
	if enable {
		fmt.Println(successTitle(what + " enabled."))
	} else {
		fmt.Println(successTitle(what + " paused."))
		fmt.Println("  It stays paused after login. Resume with uclip start " + strings.Join(flags, " ") + ".")
	}
	return nil
}

// removeIPhoneUnit retires the separate iPhone service that earlier setups
// installed. The daemon now runs iPhone sync itself.
func removeIPhoneUnit(explicit bool) error {
	unit := legacyIPhoneUnit()
	data, err := os.ReadFile(unit)
	if os.IsNotExist(err) {
		if explicit && hasLegacyIPhoneUnit() {
			// A dangling symlink must not block an explicit migration.
			if err := os.Remove(unit); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return runCommand("systemctl", "--user", "daemon-reload")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !explicit {
		wifi, managed := legacyIPhoneWifi(string(data))
		if !managed {
			// Leave custom units and pre-Go helpers to explicit iPhone setup.
			return nil
		}
		// Desktop setup must not turn a disabled bridge back on.
		if exec.Command("systemctl", "--user", "is-enabled", "--quiet", "uclip-iphone.service").Run() != nil {
			return nil
		}
		if exec.Command("systemctl", "--user", "is-active", "--quiet", "uclip-iphone.service").Run() != nil {
			fmt.Println("Leaving the inactive iPhone service in place. Run uclip setup --iphone --reuse (add --wifi if needed) to migrate it.")
			return nil
		}
		if _, err := savedPhone(); err != nil {
			return nil
		}
		settings, err := json.Marshal(iphoneSettings{WiFi: wifi})
		if err != nil {
			return err
		}
		if err := installFile(iphoneSettingsPath(), append(settings, '\n')); err != nil {
			return err
		}
	}
	if err := runCommand("systemctl", "--user", "disable", "--now", "--quiet", "uclip-iphone.service"); err != nil {
		return err
	}
	if err := os.Remove(unit); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return runCommand("systemctl", "--user", "daemon-reload")
}

// Recognize the two ExecStart forms written by v0.3.0.
func legacyIPhoneWifi(unit string) (wifi, managed bool) {
	for _, line := range strings.Split(unit, "\n") {
		if !strings.HasPrefix(line, `ExecStart=:"`) {
			continue
		}
		switch {
		case strings.HasSuffix(line, `" iphone --wifi`):
			return true, true
		case strings.HasSuffix(line, `" iphone`):
			return false, true
		}
	}
	return false, false
}

// setupAndroid pairs the phone unless reusing a saved pairing. The daemon
// runs Android sync from then on.
func setupAndroid(ctx context.Context, wifi, reuse bool) error {
	if reuse {
		p, err := loadAndroidPairing()
		if err != nil {
			return errors.New("no saved pairing: connect the phone via USB and omit --reuse")
		}
		if wifi && p.Address == "" {
			return errors.New("connect the phone by USB and omit --reuse to enable Android Wi-Fi")
		}
		return nil
	}
	fmt.Println("Only allow USB debugging for a computer you trust.")
	pairing, err := android.Pair(ctx, wifi)
	if err != nil {
		return err
	}
	return saveAndroidPairing(pairing)
}
