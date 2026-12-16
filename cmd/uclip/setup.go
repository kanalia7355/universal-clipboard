package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/urfave/cli/v3"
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

var errNoService = errors.New("no UClip background service installed")

const androidSync = runtime.GOOS == "linux"

func phoneFlags(iphoneUsage, androidUsage string) []cli.Flag {
	if runtime.GOOS == "darwin" {
		return nil
	}
	flags := []cli.Flag{&cli.BoolFlag{Name: "iphone", Usage: iphoneUsage}}
	if androidSync {
		flags = append(flags, &cli.BoolFlag{Name: "android", Usage: androidUsage})
	}
	return flags
}

func runService(_ context.Context, c *cli.Command) error {
	action := c.Name
	if c.NArg() != 0 {
		switch {
		case runtime.GOOS == "darwin":
			return fmt.Errorf("usage: uclip %s", action)
		case !androidSync:
			return fmt.Errorf("usage: uclip %s [--iphone]", action)
		}
		return fmt.Errorf("usage: uclip %s [--iphone] [--android]", action)
	}
	if phone, droid := c.Bool("iphone"), c.Bool("android"); phone || droid {
		return setPhoneSync(action, phone, droid)
	}
	if err := manageService(action); errors.Is(err, errNoService) {
		if action == "stop" {
			fmt.Println("No UClip background service is installed. To stop uclip up, press Ctrl+C in its terminal.")
			return nil
		}
		return fmt.Errorf("%w. Run uclip setup first", err)
	} else if err != nil {
		return err
	}
	if action == "stop" {
		fmt.Println(successTitle("UClip background sync stopped."))
		fmt.Println("  Resume with uclip start.")
	} else {
		fmt.Println(successTitle("UClip background sync started."))
		fmt.Println("  Check sync with uclip status.")
	}
	return nil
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
