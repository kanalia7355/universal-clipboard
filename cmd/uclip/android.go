//go:build !darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/narasaka/universal-clipboard/internal/android"
	"github.com/narasaka/universal-clipboard/internal/config"
)

func androidPairingPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "android.json")
}

func loadAndroidPairing() (android.Pairing, error) {
	var p android.Pairing
	b, err := os.ReadFile(androidPairingPath())
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, err
	}
	if p.Serial == "" {
		return p, errors.New("pairing has no serial")
	}
	return p, nil
}

func saveAndroidPairing(p android.Pairing) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return installFile(androidPairingPath(), append(b, '\n'))
}

func androidPairingHint() string {
	if !androidSync {
		return ""
	}
	p, err := loadAndroidPairing()
	if err != nil || android.HasDirectKey() {
		return ""
	}
	cmd := "uclip setup --android"
	if p.Address != "" {
		cmd += " --wifi"
	}
	return "Android sync needs the adb server used for pairing. For direct sync, stop UClip and the adb server, connect by USB and run " + cmd + " to approve UClip."
}

func warnSharedPairing() {
	if hint := androidPairingHint(); hint != "" {
		fmt.Fprintln(os.Stderr, hint)
	}
}

var runAndroidBridge = android.Run

// startAndroid runs Android sync inside the daemon when a phone is paired,
// retrying whenever the bridge stops, like startIPhone.
func startAndroid(ctx context.Context, cfg *config.Config, logger *log.Logger, wg *sync.WaitGroup) {
	if !androidSync || !cfg.AndroidEnabled {
		return
	}
	pairing, err := loadAndroidPairing()
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Printf("android: sync off: read %s: %v", androidPairingPath(), err)
		return
	}
	if hint := androidPairingHint(); hint != "" {
		logger.Print(hint)
	}
	startBridge(ctx, wg, logger, "android", func() error {
		return runAndroidBridge(ctx, pairing, cfg.Port, cfg.MaxPayloadBytes())
	})
}
