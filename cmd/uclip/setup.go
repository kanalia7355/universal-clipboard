package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func successTitle(message string) string {
	title := "✓ " + message
	if info, err := os.Stdout.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 &&
		os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" {
		title = "\033[1;32m" + title + "\033[0m"
	}
	return title
}

func setupComplete(message string, commands ...string) {
	fmt.Printf("\n%s\n  %s\n\n", successTitle("UClip setup complete"), message)
	for _, command := range commands {
		fmt.Println("  " + command)
	}
	fmt.Println()
}

func runCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// Replace a service definition without exposing a partial file.
func installFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".uclip-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
