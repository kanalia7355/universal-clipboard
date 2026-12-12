package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/iphone"
)

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	phone := fs.Bool("iphone", false, "also set up iPhone sync (wait for an unlocked iPhone via USB)")
	wifi := fs.Bool("wifi", false, "allow Wi-Fi as well as USB with --iphone")
	reuse := fs.Bool("reuse", false, "update --iphone using the saved pairing without connecting a phone")
	relay := fs.String("relay", "", "set up only the relay at host:port (e.g. :8377)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (!*phone && (*wifi || *reuse)) || (*phone && *relay != "") {
		return fmt.Errorf("usage: uclip setup [--iphone [--wifi] [--reuse] | --relay host:port]")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("setup requires systemd user services: %w", err)
	}
	if *relay != "" {
		if _, err := net.ResolveTCPAddr("tcp", *relay); err != nil {
			return fmt.Errorf("relay address: %w", err)
		}
		if err := installUnits(map[string]string{
			"uclip-relay": `[Unit]
Description=UClip encrypted clipboard relay
After=network-online.target

[Service]
ExecStart=:` + unitArg(bin) + " relay --listen " + unitArg(*relay) + `
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`,
		}); err != nil {
			return err
		}
		setupComplete("Relay configured on "+*relay+".", "Status  systemctl --user status uclip-relay")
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
	if *phone {
		if !cfg.IPhoneEnabled {
			return fmt.Errorf("set iphone_enabled to true in %s to use the iPhone helper", config.DefaultPath())
		}
		unit, err := setupIPhone(*wifi, *reuse)
		if err != nil {
			return err
		}
		units["uclip-iphone"] = unit
	}
	if err := installUnits(units); err != nil {
		return err
	}
	if !*phone {
		setupComplete("Desktop sync starts automatically at login.", "Status  uclip status")
		return nil
	}
	message := "Keep your iPhone connected by USB to sync."
	if *wifi {
		message = "Keep both devices on the same network for Wi-Fi sync."
		if !*reuse {
			message = "You can unplug your iPhone now. Keep both devices on the same network."
		}
	}
	setupComplete(message, "Status       uclip status", "iPhone logs  journalctl --user -u uclip-iphone -f")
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

func setupIPhone(wifi, reuse bool) (string, error) {
	if reuse {
		device, err := os.ReadFile(filepath.Join(filepath.Dir(config.DefaultPath()), "iphone.udid"))
		if err != nil || len(strings.TrimSpace(string(device))) == 0 {
			return "", fmt.Errorf("no saved pairing: connect an unlocked iPhone via USB and omit --reuse")
		}
	}
	if _, err := exec.LookPath("uv"); err != nil {
		return "", fmt.Errorf("install uv for the iPhone helper: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".local", "share", "uclip", "iphone")
	// Keep the installed helper intact if dependency setup or pairing fails.
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(dir, "setup-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	requirements := filepath.Join(stage, "requirements.txt")
	script := filepath.Join(stage, "bridge.py")
	bridge := filepath.Join(dir, "bridge.py")
	venv := filepath.Join(dir, "venv")
	python := filepath.Join(venv, "bin", "python")
	if err := os.WriteFile(requirements, iphone.Requirements, 0600); err != nil {
		return "", err
	}
	fmt.Println("Preparing the iPhone helper...")
	if _, err := os.Stat(python); os.IsNotExist(err) {
		if err := runCommand("uv", "venv", "--quiet", "--python", "3.13", venv); err != nil {
			return "", err
		}
	}
	if err := runCommand("uv", "pip", "install", "--quiet", "--python", python, "-r", requirements); err != nil {
		return "", err
	}
	if err := os.WriteFile(script, iphone.Bridge, 0600); err != nil {
		return "", err
	}
	args := []string{script, "--pair"}
	start := unitArg(python) + " " + unitArg(bridge)
	if wifi {
		args = append(args, "--wifi")
		start += " --wifi"
	}
	if !reuse {
		fmt.Println("Only pair with a computer you trust.")
		if err := runPairing(python, args...); err != nil {
			return "", err
		}
	}
	if err := os.Rename(script, bridge); err != nil {
		return "", err
	}
	return `[Unit]
Description=UClip native iPhone text sync
After=uclip.service network-online.target
Wants=uclip.service
PartOf=uclip.service graphical-session.target

[Service]
ExecStart=:` + start + `
Restart=always
RestartSec=3
TimeoutStopSec=5
UMask=0077
` + unitEnv("XDG_CONFIG_HOME") + `
[Install]
WantedBy=default.target
`, nil
}

// Handle Ctrl+C here so setup can clean up its staging directory.
func runPairing(python string, args ...string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cmd := exec.CommandContext(ctx, python, args...)
	// Ctrl+C reaches the whole foreground process group. Give Python time to
	// clear the spinner without interrupting its cleanup a second time.
	cmd.Cancel = nil
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("iPhone pairing canceled")
	}
	// The helper already printed the actionable error.
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return errors.New("iPhone pairing failed")
	}
	if err != nil {
		return fmt.Errorf("start iPhone pairing: %w", err)
	}
	return nil
}
