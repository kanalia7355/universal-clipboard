package clipboard

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	native "golang.design/x/clipboard"
)

func TestCopyRequiresPrivateRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if path := copySocket(); path != "" {
		t.Fatalf("using shared directory %q", path)
	}
}

// Exercise a real selection owner without touching the user's desktop.
// Xvfb chooses an unused display and reports it once it is ready.
func TestNativeX11Copy(t *testing.T) {
	bin, err := exec.LookPath("Xvfb")
	if err != nil {
		t.Skip("Xvfb unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-displayfd", "1", "-nolisten", "tcp")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatal("no display from Xvfb")
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", ":"+scanner.Text())
	t.Setenv("XAUTHORITY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	backend, err := New(Options{ServeCopy: true, MaxBytes: 128, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	changes, err := backend.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(copySocket()); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("copy socket did not open")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := CopyText(ctx, make([]byte, 129)); err == nil {
		t.Fatal("accepted oversized copy")
	}
	const text = "hello 🌍\nsecond line"
	if err := CopyText(ctx, []byte(text)); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-changes:
		if event.Item == nil || string(event.Item.Data) != text {
			t.Fatalf("unexpected clipboard event: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("clipboard change missed")
	}
	if _, err := native.WriteAll(ctx, native.Item{Format: native.FmtText, Bytes: []byte("private")}, native.Item{Format: native.Register("x-kde-passwordManagerHint"), Bytes: []byte("secret")}); err != nil {
		t.Fatal(err)
	}
	if item, err := backend.Read(ctx); err != nil || item != nil {
		t.Fatalf("sensitive item should be ignored, got item=%t, err=%v", item != nil, err)
	}
	if _, err := native.Write(ctx, native.FmtText, make([]byte, 129)); err != nil {
		t.Fatal(err)
	}
	if item, err := backend.(*linuxBackend).read(ctx); item != nil || !errors.Is(err, errSelectionTooLarge) {
		t.Fatalf("oversize item should throttle polling, got item=%t, err=%v", item != nil, err)
	}
}
