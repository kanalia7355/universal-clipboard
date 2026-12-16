package main

import (
	"context"
	"errors"

	"github.com/urfave/cli/v3"
)

var errNoBackgroundSync = errors.New("background sync is not available on Windows yet. Run uclip up to sync in the foreground")

func manageService(action string) error {
	if action == "start" {
		return errNoBackgroundSync
	}
	return errNoService
}

func setupFlags() []cli.Flag           { return nil }
func addPlatformCommands(*cli.Command) {}

func setPhoneSync(string, bool, bool) error {
	return errors.New("--iphone and --android control phone sync, which runs only on Linux")
}

func runSetup(context.Context, *cli.Command) error {
	return errNoBackgroundSync
}

func restartUpgradedServices(string) error { return nil }
