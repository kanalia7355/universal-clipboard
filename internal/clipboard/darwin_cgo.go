//go:build darwin && cgo

package clipboard

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework Foundation -framework ImageIO
#include <stdlib.h>
#include "darwin_bridge.h"
*/
import "C"

import (
	"context"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type darwinBackend struct {
	FileCache
	ImageWrite
	Snapshots
	opts Options

	mu              sync.Mutex
	lastChangeCount int64
	closed          bool
}

// New creates the native macOS AppKit NSPasteboard backend with Apple Universal Clipboard (iOS Continuity) support.
func New(opts Options) (Backend, error) {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 250 * time.Millisecond
	}
	return &darwinBackend{
		opts:            opts,
		lastChangeCount: int64(C.uclip_darwin_change_count()),
	}, nil
}

func (b *darwinBackend) Name() string {
	return "macos-appkit (NSPasteboard + Universal Clipboard)"
}

func (b *darwinBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	var res C.UClipDarwinReadResult
	syncImages := C.int(0)
	if b.opts.SyncImages {
		syncImages = 1
	}
	syncFiles := C.int(0)
	if b.opts.SyncFiles {
		syncFiles = 1
	}
	syncRemote := C.int(0)
	if b.opts.SyncRemoteApple {
		syncRemote = 1
	}

	savedPath := C.CString(b.savedPath())
	defer C.free(unsafe.Pointer(savedPath))
	C.uclip_darwin_read(syncImages, syncFiles, syncRemote, C.size_t(b.opts.MaxBytes), savedPath, &res)
	defer C.uclip_darwin_free_result(&res)

	b.mu.Lock()
	b.lastChangeCount = int64(res.change_count)
	b.mu.Unlock()

	if res.status <= 0 || res.data == nil || res.data_len == 0 {
		return nil, nil
	}

	data := C.GoBytes(unsafe.Pointer(res.data), C.int(res.data_len))
	kind := protocol.Kind(C.GoString(res.kind))
	mime := ""
	if res.mime_type != nil {
		mime = C.GoString(res.mime_type)
	}
	filename := ""
	if res.filename != nil {
		filename = C.GoString(res.filename)
	}
	html := ""
	if res.html != nil {
		html = C.GoString(res.html)
	}
	if kind == protocol.KindFile && mime == "" {
		mime = GuessFileMIME(filename, data)
	}

	return &protocol.ClipboardItem{
		Kind:          kind,
		MIMEType:      mime,
		Filename:      filename,
		HTML:          html,
		ViaContinuity: res.via_continuity == 1,
		Data:          data,
	}, nil
}

func (b *darwinBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}

	var filePath string
	if item.Kind == protocol.KindFile {
		saved, err := b.Save(b.opts.CacheDir, item.Filename, item.Data)
		if err != nil {
			return fmt.Errorf("save received file: %w", err)
		}
		filePath = saved
	}

	cKind := C.CString(string(item.Kind))
	defer C.free(unsafe.Pointer(cKind))
	cMime := C.CString(item.MIMEType)
	defer C.free(unsafe.Pointer(cMime))
	cPath := C.CString(filePath)
	defer C.free(unsafe.Pointer(cPath))
	cHTML := C.CString(item.HTML)
	defer C.free(unsafe.Pointer(cHTML))

	var dataPtr *C.uchar
	if len(item.Data) > 0 {
		dataPtr = (*C.uchar)(unsafe.Pointer(&item.Data[0]))
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	var converted C.UClipDarwinReadResult
	defer C.uclip_darwin_free_result(&converted)
	newCount := int64(C.uclip_darwin_write(cKind, cMime, cPath, cHTML, dataPtr, C.size_t(len(item.Data)), C.size_t(b.opts.MaxBytes), &converted))
	if converted.data != nil {
		b.RecordPNG(item.Hash, unsafe.Slice((*byte)(unsafe.Pointer(converted.data)), int(converted.data_len)))
	}
	b.lastChangeCount = newCount
	return nil
}

func (b *darwinBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	ch := make(chan ChangeEvent, 8)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(b.opts.PollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cc := int64(C.uclip_darwin_change_count())
				b.mu.Lock()
				changed := cc != b.lastChangeCount
				b.mu.Unlock()
				if !changed {
					continue
				}
				ev, err := b.Capture(ctx, b.Read)
				if err != nil || ev.Item == nil {
					continue
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}()
	return ch, nil
}

func (b *darwinBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}
