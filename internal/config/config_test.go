package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIPhoneSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	for data, want := range map[string]bool{
		`{}`:                          true,
		`{"shortcuts_enabled":false}`: false,
		`{"iphone_enabled":false}`:    false,
		`{"shortcuts_enabled":false,"iphone_enabled":true}`: true,
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil || cfg.IPhoneEnabled != want {
			t.Fatalf("load %s: got %+v (%v)", data, cfg, err)
		}
	}
}
