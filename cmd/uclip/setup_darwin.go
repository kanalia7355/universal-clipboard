package main

import (
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
)

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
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
	path := filepath.Join(home, "Library", "LaunchAgents", "dev.narasaka.uclip.plist")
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
