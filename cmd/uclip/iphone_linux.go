package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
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

// Swapped in tests. The delay matches the old service's RestartSec.
var (
	runIPhoneBridge    = iphone.Run
	iphoneRestartDelay = 3 * time.Second
)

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
	// Earlier setups ran the bridge as its own service. Never run two.
	if exec.Command("systemctl", "--user", "is-enabled", "--quiet", "uclip-iphone.service").Run() == nil {
		logger.Println("iphone: the separate uclip-iphone service is still enabled. Run uclip setup --iphone --reuse (add --wifi if you use it) to move iPhone sync into this service")
		return
	}
	var settings iphoneSettings
	if b, err := os.ReadFile(iphoneSettingsPath()); err == nil {
		_ = json.Unmarshal(b, &settings)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			err := runIPhoneBridge(ctx, id, settings.WiFi, cfg.Port, cfg.MaxPayloadBytes())
			if ctx.Err() != nil {
				return
			}
			logger.Printf("iphone: sync interrupted: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(iphoneRestartDelay):
			}
		}
	}()
}
