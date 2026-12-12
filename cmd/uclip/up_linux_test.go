package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
