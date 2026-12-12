//go:build linux

package clipboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	native "golang.design/x/clipboard"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type linuxBackend struct{ opts Options }

func New(opts Options) (Backend, error) {
	if err := native.Init(); err != nil {
		return nil, fmt.Errorf("connect to Wayland data-control or X11: %w", err)
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 300 * time.Millisecond
	}
	return &linuxBackend{opts: opts}, nil
}

func (b *linuxBackend) Name() string { return "linux (native Wayland/X11)" }
func (b *linuxBackend) Close() error { return nil }

var imageTypes = []string{"image/gif", "image/png", "image/jpeg", "image/webp"}

var errSelectionTooLarge = errors.New("clipboard selection exceeds payload limit")

// Read only the selected representation. Keep image/file priority when
// a file manager also advertises a text fallback.
func (b *linuxBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	item, err := b.read(ctx)
	if errors.Is(err, errSelectionTooLarge) {
		return nil, nil
	}
	return item, err
}

func (b *linuxBackend) read(ctx context.Context) (*protocol.ClipboardItem, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// X11 format enumeration omits non-MIME targets, including the
	// password-manager marker. Check the selection itself before reading.
	if sensitive, err := native.Sensitive(ctx); err != nil || sensitive {
		return nil, err
	}
	formats, err := native.Formats(ctx)
	if err != nil {
		return nil, err
	}
	offered := make(map[string]native.Format, len(formats))
	for _, f := range formats {
		name := strings.ToLower(f.MIME())
		switch name {
		case "x-kde-passwordmanagerhint", "org.nspasteboard.concealedtype", "org.nspasteboard.transienttype":
			return nil, nil
		}
		offered[name] = f
	}
	var skip error
	read := func(mime string, limit int) []byte {
		f, ok := offered[mime]
		if !ok {
			return nil
		}
		data, err := native.Read(ctx, f)
		if len(data) > limit {
			skip = errSelectionTooLarge
			return nil
		}
		if err != nil {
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
	for _, mime := range []string{"text/plain;charset=utf-8", "text/plain", "utf8_string", "string", "text"} {
		if data := read(mime, b.opts.MaxBytes); len(data) > 0 {
			return &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: data, HTML: string(read("text/html", 1<<20))}, nil
		}
	}
	return nil, skip
}

func (b *linuxBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}
	var err error
	switch item.Kind {
	case protocol.KindText:
		_, err = native.Write(ctx, native.FmtText, item.Data)
	case protocol.KindImage:
		mime := item.MIMEType
		if mime == "" {
			mime = GuessImageMIME("", item.Data)
		}
		if mime == "" {
			mime = "image/png"
		}
		_, err = native.Write(ctx, native.Register(mime), item.Data)
	case protocol.KindFile:
		path, e := SaveReceivedFile(b.opts.CacheDir, item.Filename, item.Data)
		if e != nil {
			return e
		}
		_, err = native.WriteFiles(ctx, []string{path})
	default:
		return fmt.Errorf("unsupported clipboard kind: %s", item.Kind)
	}
	return err
}

func (b *linuxBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	if b.opts.ServeCopy {
		go b.serveCopy(ctx)
	}
	ch := make(chan ChangeEvent, 1)
	go func() {
		defer close(ch)
		if os.Getenv("WAYLAND_DISPLAY") == "" {
			b.poll(ctx, ch)
			return
		}
		opts := []native.Option{native.FmtText}
		if b.opts.SyncFiles {
			opts = append(opts, native.FmtFiles)
		}
		if b.opts.SyncImages {
			for _, mime := range imageTypes {
				opts = append(opts, native.Register(mime))
			}
		}
		// Treat notifications as triggers. Read checks all sensitive markers
		// and picks one format even when the source offers several.
		for ctx.Err() == nil {
			watchCtx, stop := context.WithCancel(ctx)
			for change := range native.Watch(watchCtx, opts...) {
				if !change.Sensitive {
					select {
					case ch <- ChangeEvent{}:
					default:
					}
				}
			}
			stop()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return ch, nil
}

func (b *linuxBackend) poll(ctx context.Context, ch chan<- ChangeEvent) {
	delay := b.opts.PollInterval
	var last string
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			item, err := b.read(ctx)
			// The native reader returns a complete representation. Avoid
			// repeatedly materializing an oversized selection at full speed.
			if errors.Is(err, errSelectionTooLarge) {
				delay = max(b.opts.PollInterval, 2*time.Second)
				continue
			}
			delay = b.opts.PollInterval
			if err != nil || item == nil {
				continue
			}
			item.Hash = protocol.ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
			if item.Hash != last {
				select {
				case ch <- ChangeEvent{Item: item}:
					last = item.Hash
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
