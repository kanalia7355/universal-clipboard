package config

import (
	"path/filepath"
	"testing"
)

func TestCacheDirWithoutLocalAppData(t *testing.T) {
	t.Setenv("LOCALAPPDATA", "")
	if dir := CacheDir(); !filepath.IsAbs(dir) {
		t.Fatalf("cache dir %q depends on the working directory", dir)
	}
}

func TestCacheDirIgnoresRelativeWindowsCacheRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", "xdg-cache")
	for _, local := range []string{"cache", ""} {
		t.Setenv("LOCALAPPDATA", local)
		if dir := CacheDir(); dir != filepath.Join(home, ".cache", "uclip", "received") {
			t.Errorf("LOCALAPPDATA=%q resolved to %q outside the user profile", local, dir)
		}
	}
}
