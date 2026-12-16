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

func TestReplaceRunningExecutableKeepsUserFiles(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "uclip.exe")
	userFiles := []string{"uclip.exe.2026.old", "UCLIP.EXE.77.OLD", ".uclip-old-notes/uclip.txt", ".uclip-old-backup/uclip.exe"}
	userDirs := []string{"uclip.exe.4120.old", ".uclip-old-empty"}
	for _, name := range userFiles {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("user"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range userDirs {
		if err := os.Mkdir(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []string{"v1", "v2", "v3"} {
		if version == "v3" {
			removeOldCopies(filepath.Join(dir, "uclip-test.exe"))
		}
		candidate := filepath.Join(t.TempDir(), "uclip.exe")
		if err := os.WriteFile(candidate, []byte(version), 0755); err != nil {
			t.Fatal(err)
		}
		if version == "v1" {
			if err := os.Rename(candidate, bin); err != nil {
				t.Fatal(err)
			}
		} else if err := replaceRunningExecutable(candidate, bin); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(bin); err != nil || string(data) != "v3" {
		t.Fatalf("installed %q, %v", data, err)
	}
	for _, name := range append(userFiles, userDirs...) {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was removed", name)
		}
	}
	var old []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if data, err := os.ReadFile(filepath.Join(dir, e.Name(), "uclip.exe")); err == nil && string(data) != "user" {
			old = append(old, string(data))
		}
	}
	if len(old) != 1 || old[0] != "v2" {
		t.Fatalf("old copies left: %q", old)
	}
}
