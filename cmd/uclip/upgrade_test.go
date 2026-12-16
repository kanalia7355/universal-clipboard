package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUpgradeKeepsExistingBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake go command is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "uclip")
	if err := os.WriteFile(bin, []byte("original"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GOBIN", dir)
	// A check or no-op must never try to install. An invalid build must
	// never replace the existing CLI, even when Go reports success.
	const script = `#!/bin/sh
case "$1" in
list) echo "$RELEASE";;
install)
 test "$GOBIN" != "$PATH" && test "$4" = "github.com/narasaka/universal-clipboard/cmd/uclip@$RELEASE" || exit 1
 echo invalid > "$GOBIN/uclip"
 echo install >> "$PATH/actions";;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		version     string
		check, fail bool
	}{
		{"v0.9.9", false, false}, {"v0.10.0", false, false}, {"v0.11.0", true, false}, {"v0.11.0-beta.1", false, true}, {"v0.11.0", false, true},
	} {
		t.Setenv("RELEASE", tc.version)
		err := upgrade(t.Context(), bin, "v0.10.0", tc.check)
		if (err != nil) != tc.fail {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "actions")); err != nil || string(data) != "install\n" {
		t.Fatalf("install attempts: %q, %v", data, err)
	}
	if data, err := os.ReadFile(bin); err != nil || string(data) != "original" {
		t.Fatal("existing binary changed")
	}
}

func TestServiceExecutableSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require Developer Mode on Windows")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "uclip")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(bin, []byte("updated"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("uclip", link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(bin)
	if err != nil || !usesExecutable(link, resolved) || usesExecutable(link, resolved+"-other") {
		t.Fatal("service executable mismatch", err)
	}
}
