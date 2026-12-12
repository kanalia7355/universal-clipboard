package clipboard

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"
	native "golang.design/x/clipboard"

	"github.com/narasaka/universal-clipboard/internal/protocol"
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

// Simulate X accepting a connection and freezing before its setup reply.
// Both the initial caller and the next operation must be cancellable.
func TestStalledX11Handshake(t *testing.T) {
	path := t.TempDir() + "/display:0"
	t.Setenv("DISPLAY", path)
	t.Setenv("XAUTHORITY", path+".unused")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	listener.SetDeadline(time.Now().Add(2 * time.Second))
	b := &linuxBackend{x11: &xOwner{opening: make(chan struct{}, 1)}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := b.Read(ctx)
		done <- err
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("read stuck during handshake")
	}
	writeCtx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	err = b.Write(writeCtx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("test")})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("write while handshake stalled: %v", err)
	}
	conn.Close()
	select {
	case b.x11.opening <- struct{}{}:
		<-b.x11.opening
	case <-time.After(time.Second):
		t.Fatal("failed handshake prevented a new connection")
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
	if item, slow, err := backend.(*linuxBackend).readX11(ctx); !slow || item != nil || !errors.Is(err, errSelectionTooLarge) {
		t.Fatalf("oversize item should throttle polling, got item=%t, err=%v", item != nil, err)
	}
	// Deliver a useful text fallback immediately but avoid repeatedly
	// asking the owner to encode a large image at the normal poll rate.
	if _, err := native.WriteAll(ctx, native.Item{Format: native.Register("image/jpeg"), Bytes: make([]byte, 129)}, native.Item{Format: native.FmtText, Bytes: []byte("caption")}); err != nil {
		t.Fatal(err)
	}
	images := linuxBackend{x11: backend.(*linuxBackend).x11, opts: Options{MaxBytes: 128, SyncImages: true}}
	if item, slow, err := images.readX11(ctx); err != nil || item == nil || string(item.Data) != "caption" || !slow {
		t.Fatalf("oversized image fallback: item=%v slow=%t err=%v", item, slow, err)
	}
	for _, stale := range []string{"missing", "refused"} {
		t.Run(stale, func(t *testing.T) {
			socket := testWaylandSocket(t)
			socket.SetUnlinkOnClose(stale == "missing")
			socket.Close()
			b, err := New(Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if b.(*linuxBackend).x11 == nil {
				t.Fatal("stale Wayland socket should allow X11")
			}
		})
	}
	// An XWayland session without a data-control manager must use the
	// same INCR path as an X11-only session.
	listener := testWaylandSocket(t)
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		defer conn.Close()
		control := wlControl{conn}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		var requests [24]byte // get_registry and sync
		if _, err := io.ReadFull(conn, requests[:]); err == nil {
			control.request(wlSync, 0, wlWords(0), nil)
		}
	}()
	owner, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	data := bytes.Repeat([]byte("large clipboard 🌍\n"), 18000)
	if err := owner.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: data}); err != nil {
		t.Fatal(err)
	}
	if item, err := backend.Read(ctx); err != nil || item != nil {
		t.Fatalf("large INCR header treated as data: item=%t, err=%v", item != nil, err)
	}
	got, err := owner.Read(ctx)
	if err != nil || got == nil || !bytes.Equal(got.Data, data) {
		t.Fatalf("large X11 clipboard transfer failed (%d bytes): %v", len(data), err)
	}
	// Pause a second paste after the INCR announcement. The client must
	// still receive the original bytes if the clipboard changes mid-paste.
	reader, err := openSelection()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	stop := context.AfterFunc(ctx, reader.Close)
	defer stop()
	target, err := reader.atom("UTF8_STRING")
	if err != nil {
		t.Fatal(err)
	}
	x.ConvertSelection(reader.Conn, reader.win, reader.clipboard, target, target, x.TimeCurrentTime)
	if err := reader.wait(func(e xgb.Event) bool {
		ev, ok := e.(x.SelectionNotifyEvent)
		return ok && ev.Property == target
	}); err != nil {
		t.Fatal(err)
	}
	if err := owner.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	pasted, err := reader.readProperty(target, len(data))
	if err != nil || !bytes.Equal(pasted, data) {
		t.Fatalf("ownership change interrupted paste: %d bytes, %v", len(pasted), err)
	}
	got, err = owner.Read(ctx)
	if err != nil || got == nil || string(got.Data) != "new" {
		t.Fatalf("next paste missed new selection: %v", err)
	}
}

func TestOversizedImageWithTextFallback(t *testing.T) {
	b := linuxBackend{opts: Options{MaxBytes: 8, SyncImages: true}}
	item, err := b.selected(func(mime string, limit int) ([]byte, error) {
		switch mime {
		case "image/png":
			return nil, errSelectionTooLarge
		case "text/plain":
			return []byte("caption"), nil
		}
		return nil, nil
	})
	if err != nil || item == nil || string(item.Data) != "caption" {
		t.Fatalf("missed text fallback: %v", err)
	}
}
