//go:build windows

package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormat    = user32.NewProc("RegisterClipboardFormatW")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	procCreateWindowEx             = user32.NewProc("CreateWindowExW")
	procDestroyWindow              = user32.NewProc("DestroyWindow")

	procGlobalAlloc   = kernel32.NewProc("GlobalAlloc")
	procGlobalFree    = kernel32.NewProc("GlobalFree")
	procGlobalLock    = kernel32.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32.NewProc("RtlMoveMemory")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
	hwndMessage   = ^uintptr(2)
)

var staticWindowClass = windows.StringToUTF16Ptr("STATIC")

type privacyMarkers struct {
	privateIfPresent []uintptr
	privateUnlessSet []uintptr
}

var loadPrivacyMarkers = sync.OnceValues(func() (privacyMarkers, error) {
	present, err := registerFormats("ExcludeClipboardContentFromMonitorProcessing", "Clipboard Viewer Ignore")
	if err != nil {
		return privacyMarkers{}, err
	}
	flags, err := registerFormats("CanUploadToCloudClipboard", "CanIncludeInClipboardHistory")
	if err != nil {
		return privacyMarkers{}, err
	}
	return privacyMarkers{privateIfPresent: present, privateUnlessSet: flags}, nil
})

func registerFormats(names ...string) ([]uintptr, error) {
	ids := make([]uintptr, len(names))
	for i, name := range names {
		if ids[i] = registerFormat(name); ids[i] == 0 {
			return nil, fmt.Errorf("register clipboard format %s", name)
		}
	}
	return ids, nil
}

func registerFormat(name string) uintptr {
	id, _, _ := procRegisterClipboardFormat.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(name))))
	return id
}

func sequence() uint32 {
	n, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(n)
}

type windowsBackend struct {
	Snapshots
	opts    Options
	markers privacyMarkers

	mu      sync.Mutex
	last    uint32
	written string
}

func New(opts Options) (Backend, error) {
	if err := user32.Load(); err != nil {
		return nil, fmt.Errorf("load user32: %w", err)
	}
	markers, err := loadPrivacyMarkers()
	if err != nil {
		return nil, err
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 250 * time.Millisecond
	}
	return &windowsBackend{opts: opts, markers: markers, last: sequence()}, nil
}

func (b *windowsBackend) Name() string {
	return "windows (native Win32)"
}

func (b *windowsBackend) Close() error { return nil }

func withClipboard(ctx context.Context, fn func() error) error {
	return openClipboard(ctx, 0, fn)
}

func withOwnedClipboard(ctx context.Context, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	owner, _, err := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(staticWindowClass)), 0, 0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if owner == 0 {
		return fmt.Errorf("create clipboard owner window: %w", err)
	}
	defer procDestroyWindow.Call(owner)
	return openClipboard(ctx, owner, fn)
}

func openClipboard(ctx context.Context, owner uintptr, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("open clipboard: %w", err)
		}
		ok, _, err := procOpenClipboard.Call(owner)
		if ok != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("open clipboard: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer procCloseClipboard.Call()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("open clipboard: %w", err)
	}
	return fn()
}

func available(format uintptr) bool {
	ok, _, _ := procIsClipboardFormatAvailable.Call(format)
	return ok != 0
}

func lockData(format uintptr) (p, size uintptr, unlock func()) {
	h, _, _ := procGetClipboardData.Call(format)
	if h == 0 {
		return 0, 0, nil
	}
	p, _, _ = procGlobalLock.Call(h)
	if p == 0 {
		return 0, 0, nil
	}
	size, _, _ = procGlobalSize.Call(h)
	return p, size, func() { procGlobalUnlock.Call(h) }
}

func getData(format uintptr, limit int) ([]byte, bool) {
	p, size, unlock := lockData(format)
	if unlock == nil {
		return nil, false
	}
	defer unlock()
	if int(size) > limit {
		return nil, false
	}
	data := make([]byte, size)
	if size > 0 {
		procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&data[0])), p, size)
	}
	return data, true
}

func globalCopy(data []byte) (uintptr, error) {
	h, _, err := procGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return 0, fmt.Errorf("GlobalAlloc: %w", err)
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return 0, fmt.Errorf("GlobalLock: %w", err)
	}
	if len(data) > 0 {
		procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	}
	procGlobalUnlock.Call(h)
	return h, nil
}

func setHandle(format, h uintptr) error {
	if ok, _, err := procSetClipboardData.Call(format, h); ok == 0 {
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}

func (m privacyMarkers) private() bool {
	for _, id := range m.privateIfPresent {
		if available(id) {
			return true
		}
	}
	for _, id := range m.privateUnlessSet {
		if available(id) && !flagSet(id) {
			return true
		}
	}
	return false
}

func flagSet(format uintptr) bool {
	p, size, unlock := lockData(format)
	if unlock == nil {
		return false
	}
	defer unlock()
	if size < 4 {
		return false
	}
	var value uint32
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&value)), p, 4)
	return value != 0
}

func (b *windowsBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	item, err := b.read(ctx)
	if err == nil {
		b.written = ""
	}
	return item, err
}

func (b *windowsBackend) read(ctx context.Context) (*protocol.ClipboardItem, error) {
	var seq uint32
	var text string
	err := withClipboard(ctx, func() error {
		seq = sequence()
		if b.markers.private() || !available(cfUnicodeText) {
			return nil
		}
		data, ok := getData(cfUnicodeText, 4*(b.opts.MaxBytes+1))
		if !ok || len(data) < 2 {
			return nil
		}
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(data[2*i:])
		}
		text = windows.UTF16ToString(units)
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.last = seq
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if text == "" || len(text) > b.opts.MaxBytes {
		return nil, nil
	}
	return &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: []byte(text)}, nil
}

func (b *windowsBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}
	if item.Kind != protocol.KindText {
		return fmt.Errorf("unsupported clipboard kind on Windows: %s", item.Kind)
	}
	if !utf8.Valid(item.Data) {
		return errors.New("clipboard text is not valid UTF-8")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(item.Data), "\r\n", "\n"), "\n", "\r\n")
	units, err := windows.UTF16FromString(text)
	if err != nil {
		return errors.New("clipboard text contains a NUL character")
	}
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	h, err := globalCopy(data)
	if err != nil {
		return err
	}
	transferred := false
	defer func() {
		if !transferred {
			procGlobalFree.Call(h)
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	err = withOwnedClipboard(ctx, func() error {
		if ok, _, err := procEmptyClipboard.Call(); ok == 0 {
			return fmt.Errorf("EmptyClipboard: %w", err)
		}
		if err := setHandle(cfUnicodeText, h); err != nil {
			return err
		}
		transferred = true
		return nil
	})
	if err == nil {
		b.written = strings.ReplaceAll(text, "\r\n", "\n")
	}
	return err
}

func (b *windowsBackend) next(ctx context.Context) *protocol.ClipboardItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sequence() == b.last {
		return nil
	}
	item, err := b.read(ctx)
	if err != nil {
		return nil
	}
	own := item != nil && string(item.Data) == b.written
	b.written = ""
	if own {
		return nil
	}
	return item
}

func (b *windowsBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	ch := make(chan ChangeEvent, 1)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(b.opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			ev, _ := b.Capture(ctx, func(ctx context.Context) (*protocol.ClipboardItem, error) {
				return b.next(ctx), nil
			})
			if ev.Item == nil {
				continue
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}
