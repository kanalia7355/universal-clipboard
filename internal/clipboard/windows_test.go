//go:build windows

package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

const disposableClipboardEnv = "UCLIP_TEST_DISPOSABLE_CLIPBOARD"

func disposableClipboard(t *testing.T) *windowsBackend {
	t.Helper()
	if os.Getenv(disposableClipboardEnv) != "1" {
		t.Skipf("overwrites the Windows clipboard; set %s=1 only where the clipboard is disposable", disposableClipboardEnv)
	}
	b, err := New(Options{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return b.(*windowsBackend)
}

func utf16Bytes(s string) []byte {
	units := append(utf16.Encode([]rune(s)), 0)
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	return data
}

func copyFromAnotherApp(t *testing.T, text string, formats map[string][]byte) {
	t.Helper()
	err := withOwnedClipboard(context.Background(), func() error {
		procEmptyClipboard.Call()
		if err := setData(cfUnicodeText, utf16Bytes(text)); err != nil {
			return err
		}
		for name, data := range formats {
			if err := setData(registerFormat(name), data); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func setData(format uintptr, data []byte) error {
	h, err := globalCopy(data)
	if err != nil {
		return err
	}
	if err := setHandle(format, h); err != nil {
		procGlobalFree.Call(h)
		return err
	}
	return nil
}

func readText(t *testing.T, b *windowsBackend) string {
	t.Helper()
	item, err := b.Read(context.Background())
	if err != nil || item == nil {
		t.Fatalf("read: %v %v", item, err)
	}
	return string(item.Data)
}

func TestWindowsTextUsesCRLF(t *testing.T) {
	b := disposableClipboard(t)
	ctx := context.Background()
	want := "line one\nüñí 😀\r\nline three"
	if err := b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte(want)}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	withClipboard(ctx, func() error {
		raw, _ = getData(cfUnicodeText, 1<<20)
		return nil
	})
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	if got := windows.UTF16ToString(units); got != "line one\r\nüñí 😀\r\nline three" {
		t.Fatalf("clipboard has %q, want CRLF line breaks", got)
	}
	if got := readText(t, b); got != strings.ReplaceAll(want, "\r\n", "\n") {
		t.Fatalf("read %q", got)
	}
}

func TestWindowsSkipsPrivateText(t *testing.T) {
	b := disposableClipboard(t)
	for name, tc := range map[string]struct {
		formats map[string][]byte
		synced  bool
	}{
		"exclude":         {map[string][]byte{"ExcludeClipboardContentFromMonitorProcessing": {0}}, false},
		"viewer ignore":   {map[string][]byte{"Clipboard Viewer Ignore": {0}}, false},
		"no cloud":        {map[string][]byte{"CanUploadToCloudClipboard": {0, 0, 0, 0}}, false},
		"cloud":           {map[string][]byte{"CanUploadToCloudClipboard": {1, 0, 0, 0}}, true},
		"padded no cloud": {map[string][]byte{"CanUploadToCloudClipboard": make([]byte, 128)}, false},
		"short cloud":     {map[string][]byte{"CanUploadToCloudClipboard": {1}}, false},
		"no history":      {map[string][]byte{"CanIncludeInClipboardHistory": {0, 0, 0, 0}}, false},
		"history":         {map[string][]byte{"CanIncludeInClipboardHistory": {1, 0, 0, 0}}, true},
		"public text":     {nil, true},
	} {
		copyFromAnotherApp(t, "secret "+name, tc.formats)
		item, err := b.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if (item != nil) != tc.synced {
			t.Errorf("%s: got %v, want synced=%v", name, item, tc.synced)
		}
	}
}

func TestWindowsWriteKeepsClipboardWhenTextCannotRoundTrip(t *testing.T) {
	b := disposableClipboard(t)
	for name, data := range map[string]string{
		"embedded NUL":  "before\x00after",
		"invalid UTF-8": "bad \xff byte",
	} {
		copyFromAnotherApp(t, "copied before "+name, nil)
		if err := b.Write(context.Background(), &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte(data)}); err == nil {
			t.Errorf("%s: write succeeded", name)
		}
		if got := readText(t, b); got != "copied before "+name {
			t.Errorf("%s: clipboard has %q", name, got)
		}
	}
}

func TestWindowsWatchSkipsOwnWrites(t *testing.T) {
	b := disposableClipboard(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := b.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("from a peer")}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("own write came back as %+v", ev.Item)
	case <-time.After(10 * b.opts.PollInterval):
	}
	copyFromAnotherApp(t, "copied on Windows", nil)
	select {
	case ev := <-events:
		if ev.Item == nil || string(ev.Item.Data) != "copied on Windows" {
			t.Fatalf("event %+v", ev.Item)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no clipboard event")
	}
}

func TestWindowsReadsTextFromOversizedAllocation(t *testing.T) {
	b := disposableClipboard(t)
	err := withOwnedClipboard(context.Background(), func() error {
		procEmptyClipboard.Call()
		return setData(cfUnicodeText, append(utf16Bytes("padded"), make([]byte, 64)...))
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := readText(t, b); got != "padded" {
		t.Fatalf("read %q", got)
	}
}

func messageOnlyWindowsOfThisProcess() int {
	findWindowEx := user32.NewProc("FindWindowExW")
	count := 0
	var hwnd uintptr
	for {
		hwnd, _, _ = findWindowEx.Call(hwndMessage, hwnd, 0, 0)
		if hwnd == 0 {
			return count
		}
		var pid uint32
		windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid)
		if pid == windows.GetCurrentProcessId() {
			count++
		}
	}
}

func TestWindowsWriteDoesNotLeakClipboardOwnerWindows(t *testing.T) {
	b := disposableClipboard(t)
	before := messageOnlyWindowsOfThisProcess()
	for i := range 20 {
		if err := b.Write(context.Background(), &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte(fmt.Sprintf("write %d", i))}); err != nil {
			t.Fatal(err)
		}
	}
	if after := messageOnlyWindowsOfThisProcess(); after != before {
		t.Fatalf("process has %d message-only windows after writes, want %d", after, before)
	}
	if got := readText(t, b); got != "write 19" {
		t.Fatalf("read %q", got)
	}
}

func TestWindowsClipboardWaitReportsCancellation(t *testing.T) {
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withOwnedClipboard(context.Background(), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("hold clipboard: %v", err)
	}
	defer func() {
		close(release)
		<-done
	}()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	err := withClipboard(ctx, func() error {
		t.Error("opened a clipboard another thread holds")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestWindowsChangeWhileClipboardBusyIsReportedOnce(t *testing.T) {
	b := disposableClipboard(t)
	copyFromAnotherApp(t, "before", nil)
	held := make(chan struct{})
	change := make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- withOwnedClipboard(context.Background(), func() error {
			close(held)
			<-change
			procEmptyClipboard.Call()
			return setData(cfUnicodeText, utf16Bytes("changed while busy"))
		})
	}()
	select {
	case <-held:
	case err := <-holder:
		t.Fatalf("hold clipboard: %v", err)
	}
	read := make(chan *protocol.ClipboardItem, 1)
	go func() {
		item, _ := b.Read(context.Background())
		read <- item
	}()
	time.Sleep(100 * time.Millisecond)
	close(change)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if item := <-read; item == nil || string(item.Data) != "changed while busy" {
		t.Fatalf("read %v", item)
	}
	if item := b.next(context.Background()); item != nil {
		t.Fatalf("change read while busy was reported again as %q", item.Data)
	}
}

func TestWindowsReadAllowsRecopyOfRemoteText(t *testing.T) {
	b := disposableClipboard(t)
	if err := b.Write(t.Context(), &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}); err != nil {
		t.Fatal(err)
	}
	copyFromAnotherApp(t, "local", nil)
	if got := readText(t, b); got != "local" {
		t.Fatalf("read %q, want local", got)
	}
	copyFromAnotherApp(t, "remote", nil)
	if got := b.next(t.Context()); got == nil || string(got.Data) != "remote" {
		t.Fatalf("intentional re-copy was lost: %v", got)
	}
}
