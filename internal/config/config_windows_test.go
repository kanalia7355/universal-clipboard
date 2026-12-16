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
