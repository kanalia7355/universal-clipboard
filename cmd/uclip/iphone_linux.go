package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/iphone"
)

// iphoneSettings is saved by setup next to the pairing in iphone.udid.
type iphoneSettings struct {
	WiFi bool `json:"wifi"`
}

func iphoneSettingsPath() string {
	return filepath.Join(filepath.Dir(config.DefaultPath()), "iphone.json")
}

var runIPhoneBridge = iphone.Run

// The old unit may be disabled or temporarily stopped. Its presence still
// means setup hasn't handed responsibility to the daemon.
func legacyIPhoneUnit() string {
	return filepath.Join(filepath.Dir(filepath.Dir(config.DefaultPath())), "systemd", "user", "uclip-iphone.service")
}

func hasLegacyIPhoneUnit() bool {
	_, err := os.Lstat(legacyIPhoneUnit())
	return !errors.Is(err, os.ErrNotExist)
}

// startIPhone runs iPhone sync inside the daemon when an iPhone is paired,
// retrying whenever the bridge stops, as the separate service used to.
func startIPhone(ctx context.Context, cfg *config.Config, logger *log.Logger, wg *sync.WaitGroup) {
	if !cfg.IPhoneEnabled {
		return
	}
	id, err := savedPhone()
	if err != nil {
		return
	}
	if hasLegacyIPhoneUnit() {
		logger.Println("iphone: separate uclip-iphone service found. Run uclip setup --iphone --reuse (add --wifi if you use it) to migrate")
		return
	}
	// A saved UDID alone may belong to a disabled pre-migration install.
	data, err := os.ReadFile(iphoneSettingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var settings iphoneSettings
	if err != nil || json.Unmarshal(data, &settings) != nil {
		logger.Printf("iphone: cannot read %s. Rerun uclip setup --iphone --reuse", iphoneSettingsPath())
		return
	}
	startBridge(ctx, wg, logger, "iphone", func() error {
		return runIPhoneBridge(ctx, id, settings.WiFi, cfg.Port, cfg.MaxPayloadBytes())
	})
}

// Match the separate service's restart delay, without delaying shutdown.
var bridgeRestartDelay = 3 * time.Second

func startBridge(ctx context.Context, wg *sync.WaitGroup, logger *log.Logger, name string, run func() error) {
	wg.Go(func() {
		for ctx.Err() == nil {
			err := run()
			if ctx.Err() != nil {
				return
			}
			logger.Printf("%s: sync interrupted: %v", name, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(bridgeRestartDelay):
			}
		}
	})
}
