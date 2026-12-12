package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

func TestUpWithOccupiedPort(t *testing.T) {
	home := setupHome(t)
	if err := os.WriteFile(filepath.Join(home, "bin", "tailscale"), []byte("#!/bin/sh\necho '{}'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	for _, tc := range []struct {
		name        string
		status      int
		id          string
		wantSuccess bool
	}{
		{"same daemon", http.StatusOK, cfg.DeviceID, true},
		{"different device", http.StatusOK, "other", false},
		{"unrelated service", http.StatusOK, "", false},
		{"unhealthy daemon", http.StatusServiceUnavailable, cfg.DeviceID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/health" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(protocol.PeerHealth{DeviceID: tc.id, Version: "1.0"})
			}))
			defer server.Close()
			addr := server.Listener.Addr().(*net.TCPAddr)
			cfg.Port = addr.Port
			if err := config.Save(config.DefaultPath(), cfg); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"up"}, {"daemon", "--listen", addr.String()}, {"run", "--port", fmt.Sprint(addr.Port)}} {
				err := runCLI(args...)
				if tc.wantSuccess {
					if err != nil {
						t.Fatalf("up %v: %v", args, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), fmt.Sprint(addr.Port)) || strings.Contains(err.Error(), "bind:") {
					t.Fatalf("expected a readable port conflict, got %v", err)
				}
			}
		})
	}
}

func TestActiveServiceOnAnotherPort(t *testing.T) {
	home := setupHome(t)
	ctl := `#!/bin/sh
if [ "$3" = "--property=MainPID" ]; then echo "$SERVICE_PID"; fi
`
	if err := os.WriteFile(filepath.Join(home, "bin", "systemctl"), []byte(ctl), 0755); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"device_id":"same","version":"1.0","pid":1234}`)
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	// After a port change, the foreground listener can have the same
	// device ID as the active service still listening on the old port.
	t.Setenv("SERVICE_PID", "5678")
	if err := checkForeground(t.Context(), port); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Fatalf("active service hid the foreground listener: %v", err)
	}
	t.Setenv("SERVICE_PID", "1234")
	if err := checkForeground(t.Context(), port); err != nil {
		t.Fatalf("blocked the service's own listener: %v", err)
	}
}

func TestPhoneControlsRejectForegroundDaemon(t *testing.T) {
	home := setupHome(t)
	if err := os.WriteFile(filepath.Join(home, "bin", "systemctl"), []byte("#!/bin/sh\n[ \"$2\" != is-active ]\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(protocol.PeerHealth{DeviceID: cfg.DeviceID, Version: "1.0"})
	}))
	defer server.Close()
	cfg.Port = server.Listener.Addr().(*net.TCPAddr).Port
	if err := config.Save(config.DefaultPath(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := installFile(pairingPath(), []byte("saved\n")); err != nil {
		t.Fatal(err)
	}
	if err := installFile(iphoneSettingsPath(), []byte(`{"wifi":true}`)); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"stop", "start"} {
		if err := runCLI(action, "--iphone"); err == nil || !strings.Contains(err.Error(), "foreground") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if got, err := config.Load(config.DefaultPath()); err != nil || !got.IPhoneEnabled {
		t.Fatalf("pause was persisted: %v", err)
	}
	for _, args := range [][]string{{"setup"}, {"setup", "--iphone", "--reuse"}, {"setup", "--android", "--reuse"}} {
		if err := runCLI(args...); err == nil || !strings.Contains(err.Error(), "foreground") {
			t.Errorf("setup without legacy unit %v: %v", args, err)
		}
	}
	if settings, err := loadIPhoneSettings(); err != nil || !settings.WiFi {
		t.Fatalf("foreground setup changed Wi-Fi: %+v (%v)", settings, err)
	}
	// A partial config generates a fresh device ID on each load.
	partial := fmt.Sprintf(`{"port":%d,"iphone_enabled":true}`, cfg.Port)
	if err := installFile(config.DefaultPath(), []byte(partial)); err != nil {
		t.Fatal(err)
	}
	if err := runCLI("stop", "--iphone"); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Errorf("partial config: %v", err)
	}
	if data, err := os.ReadFile(config.DefaultPath()); err != nil || string(data) != partial {
		t.Errorf("partial config changed: %s (%v)", data, err)
	}
	if err := installFile(legacyIPhoneUnit(), []byte("[Service]\n")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"setup"}, {"setup", "--iphone", "--reuse"}} {
		if err := runCLI(args...); err == nil || !strings.Contains(err.Error(), "foreground") {
			t.Errorf("migration %v: %v", args, err)
		}
	}
	if !hasLegacyIPhoneUnit() {
		t.Fatal("setup removed the helper while the replacement port was occupied")
	}
}

func TestPhoneBridgeProfile(t *testing.T) {
	setupHome(t)
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"--external-iphone"}, false},
		{[]string{"--config", "other.json"}, false},
		{[]string{"--listen", "127.0.0.1:9000"}, false},
		{[]string{"--port", "9000"}, false},
	} {
		root := command()
		root.Command("up").Action = func(_ context.Context, c *cli.Command) error {
			if got := usePhoneBridges(c) && !c.Bool("external-iphone"); got != tc.want {
				t.Errorf("up %v: bridge=%v", tc.args, got)
			}
			return nil
		}
		if err := root.Run(t.Context(), append([]string{"uclip", "up"}, tc.args...)); err != nil {
			t.Fatal(err)
		}
	}
}
