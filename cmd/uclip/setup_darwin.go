package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"
	"howett.net/plist"
)

const agentLabel = "dev.narasaka.uclip"

func agentPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist")
}

func manageService(action string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := agentPath(home)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return errNoService
	} else if err != nil {
		return err
	}
	// KeepAlive would relaunch a killed process. Unload the agent for this
	// session, leaving the plist in place for the next login.
	agents, err := exec.Command("launchctl", "list").Output()
	if err != nil {
		return fmt.Errorf("list launch agents: %w", err)
	}
	loaded := slices.Contains(strings.Fields(string(agents)), agentLabel)
	if loaded == (action == "start") {
		return nil
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if action == "stop" {
		return runCommand("launchctl", "bootout", domain+"/"+agentLabel)
	}
	return runCommand("launchctl", "bootstrap", domain, path)
}

func setupFlags() []cli.Flag           { return nil }
func addPlatformCommands(*cli.Command) {}
func checkDisplayMigration()           {}
func migrateOnServiceStart() bool      { return false }

func setPhoneSync(string, bool, bool) error {
	return errors.New("--iphone and --android control phone sync, which runs on Linux and Windows")
}

func runSetup(_ context.Context, c *cli.Command) error {
	if c.NArg() != 0 {
		return fmt.Errorf("usage: uclip setup")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	logs := filepath.Join(home, "Library", "Logs", "uclip")
	if err := os.MkdirAll(logs, 0755); err != nil {
		return err
	}
	path := agentPath(home)
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>dev.narasaka.uclip</string>
    <key>ProgramArguments</key><array><string>%s</string><string>up</string></array>
    <key>LimitLoadToSessionType</key><string>Aqua</string>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/Applications/Tailscale.app/Contents/MacOS</string>
    </dict>
    <key>StandardOutPath</key><string>%s/uclip.log</string>
    <key>StandardErrorPath</key><string>%s/uclip.err.log</string>
</dict>
</plist>
`, html.EscapeString(bin), html.EscapeString(logs), html.EscapeString(logs))
	if err := installFile(path, []byte(plist)); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	// There is no existing job to unload on first install.
	_ = exec.Command("launchctl", "bootout", domain, path).Run()
	if err := runCommand("launchctl", "bootstrap", domain, path); err != nil {
		return err
	}
	setupComplete("Desktop sync starts automatically at login.", "Status  uclip status")
	return nil
}

func restartUpgradedServices(bin string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(agentPath(home))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var agent struct{ ProgramArguments []string }
	if _, err := plist.Unmarshal(data, &agent); err != nil {
		return err
	}
	if len(agent.ProgramArguments) == 0 || !usesExecutable(agent.ProgramArguments[0], bin) {
		return nil
	}
	agents, err := exec.Command("launchctl", "list").Output()
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(agents)), agentLabel) {
		return nil
	}
	return runCommand("launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", os.Getuid(), agentLabel))
}
