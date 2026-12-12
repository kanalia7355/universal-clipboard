package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/narasaka/universal-clipboard/iphone"
)

func setupHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home space")
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("PATH", bin)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	t.Setenv("DISPLAY", "")
	for _, tool := range []string{"systemctl", "wl-copy", "wl-paste", "uv"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\necho \"$0 $@\" >> \"$HOME/calls\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func TestSetupIPhone(t *testing.T) {
	home := setupHome(t)
	dir := filepath.Join(home, ".local/share/uclip/iphone")
	if err := os.MkdirAll(filepath.Join(dir, "venv/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(dir, "venv/bin/python")
	if err := os.WriteFile(python, []byte("#!/bin/sh\necho \"$@\" >> \"$HOME/calls\"\n"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := runSetup([]string{"--iphone", "--wifi"}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "bridge.py")); err != nil || !bytes.Equal(got, iphone.Bridge) {
		t.Fatalf("install bridge: %v", err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"uclip":        unitArg(bin) + " up",
		"uclip-iphone": unitArg(python) + " " + unitArg(filepath.Join(dir, "bridge.py")) + " --wifi",
	} {
		unit, err := os.ReadFile(filepath.Join(home, "config/systemd/user", name+".service"))
		if err != nil || !strings.Contains(string(unit), want) || strings.Contains(string(unit), "--pair") {
			t.Fatalf("unexpected %s unit: %s (%v)", name, unit, err)
		}
	}
	calls, err := os.ReadFile(filepath.Join(home, "calls"))
	if err != nil || !strings.Contains(string(calls), "bridge.py --pair --wifi") || !strings.Contains(string(calls), "--user restart") {
		t.Fatalf("unexpected setup commands: %s (%v)", calls, err)
	}
}

func TestSetupRejectsInvalidOptionsBeforeStartingServices(t *testing.T) {
	home := setupHome(t)
	for _, args := range [][]string{{"--wifi"}, {"--iphone", "--relay", ":8377"}, {"--iphone", "--reuse"}, {"--relay", "bad"}} {
		if err := runSetup(args); err == nil {
			t.Fatalf("expected error for %v", args)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "calls")); !os.IsNotExist(err) {
		t.Fatal("unexpected external command")
	}
}

func TestSetupHeadlessRelay(t *testing.T) {
	home := setupHome(t)
	t.Setenv("WAYLAND_DISPLAY", "")
	if err := runSetup([]string{"--relay", ":8378"}); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(filepath.Join(home, "config/systemd/user/uclip-relay.service"))
	if err != nil || !strings.Contains(string(unit), `relay --listen ":8378"`) {
		t.Fatalf("unexpected relay unit: %s (%v)", unit, err)
	}
}

func TestPairFailurePreservesInstalledHelper(t *testing.T) {
	home := setupHome(t)
	dir := filepath.Join(home, ".local/share/uclip/iphone")
	if err := os.MkdirAll(filepath.Join(dir, "venv/bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "venv/bin/python"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(dir, "bridge.py")
	if err := os.WriteFile(bridge, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{"--iphone"}); err == nil || !strings.Contains(err.Error(), "pairing failed") {
		t.Fatalf("expected pairing failure, got %v", err)
	}
	if data, err := os.ReadFile(bridge); err != nil || string(data) != "previous" {
		t.Fatalf("helper changed: %q (%v)", data, err)
	}
	if calls, err := os.ReadFile(filepath.Join(home, "calls")); err != nil || strings.Contains(string(calls), "systemctl") {
		t.Fatalf("unexpected commands: %s (%v)", calls, err)
	}
}

func TestBackgroundSyncControls(t *testing.T) {
	home := setupHome(t)
	ctl := `#!/bin/sh
case "$2" in
  show) echo "$LOAD_STATE" ;;
  is-enabled) test "$PHONE_ENABLED" = yes ;;
  start|stop) echo "$@" >> "$HOME/actions" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(home, "bin", "systemctl"), []byte(ctl), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOAD_STATE", "not-found")
	if err := runService("stop", nil); err != nil {
		t.Fatal(err)
	}
	if err := runService("start", nil); err == nil || !strings.Contains(err.Error(), "uclip setup") {
		t.Fatalf("expected setup guidance, got %v", err)
	}
	t.Setenv("LOAD_STATE", "loaded")
	t.Setenv("PHONE_ENABLED", "yes")
	for _, action := range []string{"stop", "stop", "start", "start"} {
		if err := runService(action, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PHONE_ENABLED", "no")
	if err := runService("start", nil); err != nil {
		t.Fatal(err)
	}
	if err := runService("stop", []string{"unexpected"}); err == nil {
		t.Fatal("unexpected arguments should prevent a stop")
	}
	want := `--user stop uclip.service
--user stop uclip.service
--user start uclip.service uclip-iphone.service
--user start uclip.service uclip-iphone.service
--user start uclip.service
`
	if got, err := os.ReadFile(filepath.Join(home, "actions")); err != nil || string(got) != want {
		t.Fatalf("unexpected systemctl actions: %s (%v)", got, err)
	}
}
