//go:build linux

package clipboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type linuxBackend struct {
	FileCache
	Snapshots
	opts Options
	x11  *xOwner
	wl   wlOwner
}

func New(opts Options) (Backend, error) {
	// A user service may retain the previous session's WAYLAND_DISPLAY.
	// A missing socket permits X11 fallback, but a slow registry should
	// trigger a restart so we don't get stuck on XWayland.
	err := errNoDataControl
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		err = withWayland(context.Background(), func(wlControl) error { return nil })
	}
	var owner *xOwner
	staleSocket := errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
	if errors.Is(err, errNoDataControl) || (staleSocket && os.Getenv("DISPLAY") != "") {
		owner = &xOwner{}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s, err := openSelection(ctx)
		if err != nil {
			return nil, fmt.Errorf("connect to Wayland data-control or X11: %w", err)
		}
		s.Close()
	} else if err != nil {
		return nil, fmt.Errorf("probe Wayland data-control: %w", err)
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 300 * time.Millisecond
	}
	return &linuxBackend{opts: opts, x11: owner}, nil
}

func (b *linuxBackend) Name() string {
	if b.x11 != nil {
		return "linux (native X11)"
	}
	return "linux (native Wayland)"
}

func (b *linuxBackend) Close() error {
	if b.x11 != nil {
		b.x11.close()
	} else {
		b.wl.close()
	}
	return nil
}

var imageTypes = []string{"image/gif", "image/png", "image/jpeg", "image/webp"}

var errSelectionTooLarge = errors.New("clipboard selection exceeds payload limit")

// Read only the selected representation. Keep image/file priority when
// a file manager also advertises a text fallback.
func (b *linuxBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	var item *protocol.ClipboardItem
	var err error
	if b.x11 != nil {
		item, _, err = b.readX11(ctx)
	} else {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		item, err = b.readWayland(ctx)
	}
	if errors.Is(err, errSelectionTooLarge) {
		return nil, nil
	}
	return item, err
}

func sensitiveFormat(name string) bool {
	switch name {
	case "x-kde-passwordmanagerhint", "org.nspasteboard.concealedtype", "org.nspasteboard.transienttype":
		return true
	}
	return false
}

func (b *linuxBackend) selected(fetch func(string, int) ([]byte, error)) (*protocol.ClipboardItem, error) {
	var skip error
	read := func(mime string, limit int) []byte {
		data, err := fetch(mime, limit)
		if len(data) > limit || errors.Is(err, errSelectionTooLarge) {
			skip = errSelectionTooLarge
			return nil
		}
		if err != nil {
			skip = err
			return nil
		}
		return data
	}
	if b.opts.SyncImages {
		for _, mime := range imageTypes {
			if data := read(mime, b.opts.MaxBytes); len(data) > 0 {
				return &protocol.ClipboardItem{Kind: protocol.KindImage, MIMEType: mime, Data: data}, nil
			}
		}
	}
	if b.opts.SyncFiles {
		if data := read("text/uri-list", 64<<10); len(data) > 0 {
			if item, ok := b.itemFromFileURIList(string(data)); ok {
				return item, nil
			}
		}
	}
	// An oversized image or file list can still have a small text fallback.
	previous := skip
	skip = nil
	for _, mime := range []string{"utf8_string", "text/plain;charset=utf-8", "text/plain", "string", "text"} {
		if data := read(mime, b.opts.MaxBytes); len(data) > 0 {
			return &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: data, HTML: string(read("text/html", 1<<20))}, nil
		}
		if errors.Is(skip, errSelectionTooLarge) {
			break // Avoid retrying text aliases.
		}
	}
	if skip == nil {
		skip = previous
	}
	return nil, skip
}

func (b *linuxBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}
	data := item.Data
	var mimes []string
	switch item.Kind {
	case protocol.KindText:
		mimes = []string{"UTF8_STRING", "text/plain;charset=utf-8", "text/plain", "STRING", "TEXT"}
	case protocol.KindImage:
		mime := item.MIMEType
		if mime == "" {
			mime = GuessImageMIME("", data)
		}
		if mime == "" {
			mime = "image/png"
		}
		mimes = []string{mime}
	case protocol.KindFile:
		path, err := b.Save(b.opts.CacheDir, item.Filename, data)
		if err != nil {
			return err
		}
		mimes, data = []string{"text/uri-list"}, []byte(FormatFileURI(path))
	default:
		return fmt.Errorf("unsupported clipboard kind: %s", item.Kind)
	}
	if b.x11 != nil {
		return b.x11.publish(ctx, mimes, data)
	}
	return b.wl.publish(ctx, mimes, data)
}

func (b *linuxBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	if b.opts.ServeCopy {
		go b.serveCopy(ctx)
	}
	ch := make(chan ChangeEvent, 1)
	go func() {
		defer close(ch)
		if b.x11 != nil {
			b.poll(ctx, ch)
			return
		}
		watchWayland(ctx, ch)
	}()
	return ch, nil
}

func (b *linuxBackend) poll(ctx context.Context, ch chan<- ChangeEvent) {
	delay := b.opts.PollInterval
	var last string
	var lastPoll uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			var oversized bool
			ev, err := b.Capture(ctx, func(ctx context.Context) (*protocol.ClipboardItem, error) {
				item, large, err := b.readX11(ctx)
				oversized = large
				return item, err
			})
			item := ev.Item
			delay = b.opts.PollInterval
			if oversized {
				// Even a successful text fallback can require the source to
				// encode a large image on every poll.
				delay = max(delay, 2*time.Second)
			}
			if err != nil || item == nil {
				continue
			}
			hash := protocol.ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
			consecutive := ev.Sequence == lastPoll+1
			lastPoll = ev.Sequence
			if !consecutive || hash != last {
				select {
				case ch <- ev:
					last = hash
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

func (b *linuxBackend) itemFromFileURIList(raw string) (*protocol.ClipboardItem, bool) {
	paths := ParseFileURIList(raw)
	if len(paths) != 1 {
		return nil, false
	}
	p := paths[0]
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Size() <= 0 || int(info.Size()) > b.opts.MaxBytes {
		return nil, false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	if b.opts.SyncImages && IsDirectImageExt(p) {
		mime := GuessImageMIME(p, data)
		if mime == "" {
			mime = "image/png"
		}
		return &protocol.ClipboardItem{
			Kind:     protocol.KindImage,
			MIMEType: mime,
			Data:     data,
		}, true
	}
	return &protocol.ClipboardItem{
		Kind:     protocol.KindFile,
		MIMEType: GuessFileMIME(p, data),
		Filename: filepath.Base(p),
		Data:     data,
	}, true
}
