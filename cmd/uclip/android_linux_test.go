package main

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/narasaka/universal-clipboard/internal/android"
	"github.com/narasaka/universal-clipboard/internal/config"
)

func TestStartAndroidRetriesBridge(t *testing.T) {
	setupHome(t)
	want := android.Pairing{Serial: "R5CT0000000", Address: "192.0.2.7:5555"}
	if err := saveAndroidPairing(want); err != nil {
		t.Fatal(err)
	}
	calls := make(chan android.Pairing, 8)
	oldRun, oldDelay := runAndroidBridge, bridgeRestartDelay
	runAndroidBridge = func(_ context.Context, p android.Pairing, _, _ int) error {
		calls <- p
		return errors.New("phone asleep")
	}
	bridgeRestartDelay = time.Millisecond
	t.Cleanup(func() { runAndroidBridge, bridgeRestartDelay = oldRun, oldDelay })

	var out syncBuffer
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	startAndroid(ctx, config.Default(), log.New(&out, "", 0), &wg)
	for range 2 {
		select {
		case p := <-calls:
			if p != want {
				t.Fatalf("unexpected pairing: %+v", p)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("bridge not retried; log:\n%s", out.String())
		}
	}
	cancel()
	wg.Wait()
	if !strings.Contains(out.String(), "android: sync interrupted: phone asleep") {
		t.Fatalf("unexpected log:\n%s", out.String())
	}
}

func TestStartAndroidWithoutPairingOrSetting(t *testing.T) {
	setupHome(t)
	called := false
	oldRun := runAndroidBridge
	runAndroidBridge = func(context.Context, android.Pairing, int, int) error { called = true; return nil }
	t.Cleanup(func() { runAndroidBridge = oldRun })
	var wg sync.WaitGroup
	startAndroid(context.Background(), config.Default(), log.New(&syncBuffer{}, "", 0), &wg)
	wg.Wait()
	if called {
		t.Fatal("bridge started without a pairing")
	}
	if err := saveAndroidPairing(android.Pairing{Serial: "R5CT0000000"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AndroidEnabled = false
	startAndroid(context.Background(), cfg, log.New(&syncBuffer{}, "", 0), &wg)
	wg.Wait()
	if called {
		t.Fatal("bridge started with android_enabled false")
	}
}

func TestAndroidPairingHint(t *testing.T) {
	setupHome(t)
	if hint := androidPairingHint(); hint != "" {
		t.Fatal(hint)
	}
	for _, address := range []string{"", "192.0.2.8:5555"} {
		if err := saveAndroidPairing(android.Pairing{Serial: "paired", Address: address}); err != nil {
			t.Fatal(err)
		}
		hint := androidPairingHint()
		if !strings.Contains(hint, "adb server") || !strings.Contains(hint, "setup --android") || strings.Contains(hint, "--wifi") != (address != "") {
			t.Errorf("hint %q", hint)
		}
	}
	if err := installFile(filepath.Join(filepath.Dir(androidPairingPath()), "android.key"), []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if hint := androidPairingHint(); hint != "" {
		t.Fatal(hint)
	}
}
