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
	"slices"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/iphone"
)

func setupFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "iphone", Usage: "also set up iPhone sync (requires an unlocked iPhone via USB)"},
		&cli.BoolFlag{Name: "wifi", Usage: "allow Wi-Fi as well as USB with --iphone"},
		&cli.BoolFlag{Name: "reuse", Usage: "update --iphone using the saved pairing without connecting a phone"},
		&cli.StringFlag{Name: "relay", Usage: "set up only the relay at host:port (e.g. :8377)"},
	}
}

func runSetup(ctx context.Context, c *cli.Command) error {
	phone, wifi, reuse, relay := c.Bool("iphone"), c.Bool("wifi"), c.Bool("reuse"), c.String("relay")
	if c.NArg() != 0 || (!phone && (wifi || reuse)) || (phone && relay != "") {
		return fmt.Errorf("usage: uclip setup [--iphone [--wifi] [--reuse] | --relay host:port]")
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
		if err := installUnits(map[string]string{
			"uclip-relay": `[Unit]
Description=UClip encrypted clipboard relay
After=network-online.target

[Service]
ExecStart=:` + unitArg(bin) + " relay --listen " + unitArg(relay) + `
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`,
		}); err != nil {
			return err
		}
		setupComplete("Relay configured on "+relay+".", "Status  systemctl --user status uclip-relay")
		return nil
	}
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
		return fmt.Errorf("run uclip setup in your Wayland or X11 session")
	}
	backend, err := clipboard.New(clipboard.Options{})
	if err != nil {
		return err
	}
	backend.Close()
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return err
	}

	units := map[string]string{
		"uclip": `[Unit]
Description=UClip desktop clipboard sync
After=graphical-session.target network-online.target
PartOf=graphical-session.target

[Service]
ExecStart=:` + unitArg(bin) + ` up
Restart=always
RestartSec=2
` + unitEnv("WAYLAND_DISPLAY", "DISPLAY", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME") + `
[Install]
WantedBy=default.target
`,
	}
	if phone {
		if !cfg.IPhoneEnabled {
			return fmt.Errorf("set iphone_enabled to true in %s to use the iPhone helper", config.DefaultPath())
		}
		if err := setupIPhone(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	if err := removeIPhoneUnit(); err != nil {
		return err
	}
	if err := installUnits(units); err != nil {
		return err
	}
	if !phone {
		setupComplete("Desktop sync starts automatically at login.", "Status  uclip status")
		return nil
	}
	message := "Keep your iPhone connected by USB to sync."
	if wifi {
		message = "Keep both devices on the same network for Wi-Fi sync."
		if !reuse {
			message = "You can unplug your iPhone now. Keep both devices on the same network."
		}
	}
	setupComplete(message, "Status  uclip status", "Logs    journalctl --user -u uclip -f")
	return nil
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

func manageService(action string) error {
	state, err := exec.Command("systemctl", "--user", "show", "--property=LoadState", "--value", "uclip.service").Output()
	if err != nil {
		return fmt.Errorf("check UClip user service: %w", err)
	}
	if strings.TrimSpace(string(state)) == "not-found" {
		return errNoService
	}

	// PartOf=uclip.service propagates stops to the iPhone helper, but starts
	// must explicitly include the helper when the user has enabled it.
	args := []string{"--user", action, "uclip.service"}
	if action == "start" && exec.Command("systemctl", "--user", "is-enabled", "--quiet", "uclip-iphone.service").Run() == nil {
		args = append(args, "uclip-iphone.service")
	}
	return runCommand("systemctl", args...)
}

func installUnits(units map[string]string) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	var names []string
	for name, content := range units {
		file := name + ".service"
		if err := installFile(filepath.Join(dir, "systemd", "user", file), []byte(content)); err != nil {
			return err
		}
		names = append(names, file)
	}
	if err := runCommand("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := runCommand("systemctl", append([]string{"--user", "enable", "--quiet"}, names...)...); err != nil {
		return err
	}
	return runCommand("systemctl", append([]string{"--user", "restart"}, names...)...)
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
	if reuse {
		if _, err := savedPhone(); err != nil {
			return err
		}
	} else {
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
	cmd.Commands = append(cmd.Commands, &cli.Command{
		Name: "iphone", Usage: "Run the paired iPhone bridge in the foreground (uclip up already runs it; stop the service first)",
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
		return errors.New("iPhone sync is disabled in config.json")
	}
	return iphone.Run(ctx, id, c.Bool("wifi"), cfg.Port, cfg.MaxPayloadBytes())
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
		if strings.Contains(string(data), "\nExecStart=:"+unitArg(bin)+" ") {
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

// setPhoneSync pauses or resumes one phone by saving iphone_enabled and then restarts the service so it takes effect. stop
// leaves a stopped service stopped; start starts it.
func setPhoneSync(action string, phone bool) error {
	enable := action == "start"
	if phone && exec.Command("systemctl", "--user", "is-enabled", "--quiet", "uclip-iphone.service").Run() == nil {
		return errors.New("iPhone sync still runs in the separate uclip-iphone service. Run uclip setup --iphone --reuse (add --wifi if you use it) first")
	}
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	var names, flags []string
	if phone {
		cfg.IPhoneEnabled = enable
		names, flags = append(names, "iPhone"), append(flags, "--iphone")
	}
	if err := config.Save(path, cfg); err != nil {
		return err
	}
	what := strings.Join(names, " and ") + " sync"
	state, err := exec.Command("systemctl", "--user", "show", "--property=LoadState", "--value", "uclip.service").Output()
	if err != nil {
		return fmt.Errorf("check UClip user service: %w", err)
	}
	if strings.TrimSpace(string(state)) == "not-found" {
		onOff := "off"
		if enable {
			onOff = "on"
		}
		fmt.Printf("Saved %s as %s. Run uclip setup to start background sync.\n", what, onOff)
		return nil
	}
	restart := "try-restart"
	if enable {
		restart = "restart"
	}
	if err := runCommand("systemctl", "--user", restart, "uclip.service"); err != nil {
		return err
	}
	if enable {
		fmt.Println(successTitle(what + " resumed."))
		fmt.Println("  Check sync with uclip status.")
	} else {
		fmt.Println(successTitle(what + " paused."))
		fmt.Printf("  It stays paused after login. Resume with uclip start %s.\n", strings.Join(flags, " "))
	}
	return nil
}

// removeIPhoneUnit retires the separate iPhone service that earlier setups
// installed. The daemon now runs iPhone sync itself.
func removeIPhoneUnit() error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	unit := filepath.Join(dir, "systemd", "user", "uclip-iphone.service")
	data, err := os.ReadFile(unit)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// The old unit held the Wi-Fi choice as "uclip iphone --wifi". Keep it,
	// unless iPhone setup has just saved a new choice.
	if _, err := os.Stat(iphoneSettingsPath()); os.IsNotExist(err) {
		settings, _ := json.Marshal(iphoneSettings{WiFi: unitUsesWifi(string(data))})
		if err := installFile(iphoneSettingsPath(), append(settings, '\n')); err != nil {
			return err
		}
	}
	if err := runCommand("systemctl", "--user", "disable", "--now", "--quiet", "uclip-iphone.service"); err != nil {
		return err
	}
	return os.Remove(unit)
}

func unitUsesWifi(unit string) bool {
	for _, line := range strings.Split(unit, "\n") {
		if strings.HasPrefix(line, "ExecStart=") && slices.Contains(strings.Fields(line), "--wifi") {
			return true
		}
	}
	return false
}
