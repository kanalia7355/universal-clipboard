//go:build linux

package clipboard

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type linuxMode int

const (
	modeWayland linuxMode = iota
	modeX11
)

type linuxBackend struct {
	opts      Options
	mode      linuxMode
	wlCopyBin string
	wlPaste   string
	xclipBin  string

	mu        sync.Mutex
	activeCmd *exec.Cmd
	closed    bool
}

// New creates the best available Linux clipboard backend (Wayland wl-clipboard or X11 xclip).
func New(opts Options) (Backend, error) {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 300 * time.Millisecond
	}

	b := &linuxBackend{opts: opts}

	wlCopy, errCopy := exec.LookPath("wl-copy")
	wlPaste, errPaste := exec.LookPath("wl-paste")
	if os.Getenv("WAYLAND_DISPLAY") != "" && errCopy == nil && errPaste == nil {
		b.mode = modeWayland
		b.wlCopyBin = wlCopy
		b.wlPaste = wlPaste
		return b, nil
	}

	xclip, errXclip := exec.LookPath("xclip")
	if os.Getenv("DISPLAY") != "" && errXclip == nil {
		b.mode = modeX11
		b.xclipBin = xclip
		return b, nil
	}

	// If Wayland binaries exist even when WAYLAND_DISPLAY is injected later via systemd env
	if errCopy == nil && errPaste == nil {
		b.mode = modeWayland
		b.wlCopyBin = wlCopy
		b.wlPaste = wlPaste
		return b, nil
	}
	if errXclip == nil {
		b.mode = modeX11
		b.xclipBin = xclip
		return b, nil
	}

	return nil, errors.New("no clipboard utility found: install wl-clipboard (Wayland) or xclip (X11)")
}

func (b *linuxBackend) Name() string {
	if b.mode == modeWayland {
		return "linux-wayland (wl-clipboard)"
	}
	return "linux-x11 (xclip)"
}

func (b *linuxBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	if b.mode == modeWayland {
		return b.readWayland(ctx)
	}
	return b.readX11(ctx)
}

func (b *linuxBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}
	if b.mode == modeWayland {
		return b.writeWayland(ctx, item)
	}
	return b.writeX11(ctx, item)
}

func (b *linuxBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	ch := make(chan ChangeEvent, 8)
	if b.mode == modeWayland {
		go b.watchWayland(ctx, ch)
		return ch, nil
	}
	go b.watchX11(ctx, ch)
	return ch, nil
}

func (b *linuxBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.stopActiveCmdLocked()
	return nil
}

func (b *linuxBackend) stopActiveCmdLocked() {
	if b.activeCmd != nil && b.activeCmd.Process != nil {
		_ = b.activeCmd.Process.Kill()
		// The reaper started in writeWayland owns the only call to Wait.
	}
	b.activeCmd = nil
}

func (b *linuxBackend) watchWayland(ctx context.Context, ch chan<- ChangeEvent) {
	defer close(ch)
	backoff := 200 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, b.wlPaste, "--watch", "sh", "-c", "echo uclip_change")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				continue
			}
		}
		if err := cmd.Start(); err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if backoff < 5*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		backoff = 200 * time.Millisecond

		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "" {
				continue
			}
			select {
			case ch <- ChangeEvent{}:
			default:
				// Coalesce bursty clipboard events
			}
		}
		_ = cmd.Wait()

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

func (b *linuxBackend) readWayland(ctx context.Context) (*protocol.ClipboardItem, error) {
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	out, err := exec.CommandContext(rctx, b.wlPaste, "--list-types").Output()
	if err != nil {
		// Empty clipboard exits non-zero ("Nothing is copied")
		return nil, nil
	}
	types := parseTypeLines(string(out))
	if len(types) == 0 {
		return nil, nil
	}

	// Skip password managers / sensitive copies
	if hasType(types, "x-kde-passwordManagerHint") {
		hint, _ := b.wlPasteType(rctx, "x-kde-passwordManagerHint", 64)
		if strings.EqualFold(strings.TrimSpace(string(hint)), "secret") || len(hint) == 0 {
			return nil, nil
		}
	}
	if hasType(types, "org.nspasteboard.ConcealedType") || hasType(types, "org.nspasteboard.TransientType") {
		return nil, nil
	}

	// 1. Images (prioritize GIF for animations, then PNG, JPEG, WebP)
	if b.opts.SyncImages {
		for _, mime := range []string{"image/gif", "image/png", "image/jpeg", "image/webp"} {
			if hasType(types, mime) {
				data, err := b.wlPasteType(rctx, mime, b.opts.MaxBytes)
				if err != nil || len(data) == 0 {
					continue
				}
				return &protocol.ClipboardItem{
					Kind:     protocol.KindImage,
					MIMEType: mime,
					Data:     data,
				}, nil
			}
		}
	}

	// 2. Copied files (media/documents from file manager)
	if b.opts.SyncFiles && hasType(types, "text/uri-list") {
		raw, err := b.wlPasteType(rctx, "text/uri-list", 64*1024)
		if err == nil && len(raw) > 0 {
			if item, ok := b.itemFromFileURIList(string(raw)); ok {
				return item, nil
			}
		}
	}

	// 3. Plain text (+ optional HTML)
	for _, mime := range []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING", "STRING", "TEXT"} {
		if hasType(types, mime) {
			data, err := b.wlPasteType(rctx, mime, b.opts.MaxBytes)
			if err != nil || len(data) == 0 {
				continue
			}
			item := &protocol.ClipboardItem{
				Kind:     protocol.KindText,
				MIMEType: "text/plain;charset=utf-8",
				Data:     data,
			}
			if hasType(types, "text/html") {
				if htmlBytes, err := b.wlPasteType(rctx, "text/html", 1<<20); err == nil && len(htmlBytes) > 0 {
					item.HTML = string(htmlBytes)
				}
			}
			return item, nil
		}
	}

	return nil, nil
}

func (b *linuxBackend) wlPasteType(ctx context.Context, mimeType string, maxBytes int) ([]byte, error) {
	cmd := exec.CommandContext(ctx, b.wlPaste, "--no-newline", "--type", mimeType)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := protocol.ReadLimited(stdout, maxBytes)
	if readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, readErr
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return data, nil
}

func (b *linuxBackend) writeWayland(ctx context.Context, item *protocol.ClipboardItem) error {
	var mimeType string
	var payload []byte

	switch item.Kind {
	case protocol.KindText:
		mimeType = "text/plain;charset=utf-8"
		payload = item.Data
	case protocol.KindImage:
		mimeType = item.MIMEType
		if mimeType == "" {
			mimeType = GuessImageMIME("", item.Data)
		}
		if mimeType == "" {
			mimeType = "image/png"
		}
		payload = item.Data
	case protocol.KindFile:
		savedPath, err := SaveReceivedFile(b.opts.CacheDir, item.Filename, item.Data)
		if err != nil {
			return fmt.Errorf("save received file: %w", err)
		}
		mimeType = "text/uri-list"
		payload = []byte(FormatFileURI(savedPath))
	default:
		return fmt.Errorf("unsupported clipboard kind: %s", item.Kind)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.stopActiveCmdLocked()

	cmd := exec.Command(b.wlCopyBin, "--foreground", "--type", mimeType)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if _, err := io.Copy(stdin, bytes.NewReader(payload)); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	if err := stdin.Close(); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	b.activeCmd = cmd

	// Reap cmd automatically when another application takes selection ownership.
	go func(c *exec.Cmd) {
		_ = c.Wait()
		b.mu.Lock()
		if b.activeCmd == c {
			b.activeCmd = nil
		}
		b.mu.Unlock()
	}(cmd)

	// Give wl-copy a brief moment to register the Wayland selection offer.
	select {
	case <-ctx.Done():
	case <-time.After(40 * time.Millisecond):
	}
	return nil
}

func (b *linuxBackend) watchX11(ctx context.Context, ch chan<- ChangeEvent) {
	defer close(ch)
	ticker := time.NewTicker(b.opts.PollInterval)
	defer ticker.Stop()

	var lastHash string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			item, err := b.readX11(ctx)
			if err != nil || item == nil {
				continue
			}
			h := protocol.ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
			if h != lastHash {
				lastHash = h
				item.Hash = h
				select {
				case ch <- ChangeEvent{Item: item}:
				default:
				}
			}
		}
	}
}

func (b *linuxBackend) readX11(ctx context.Context) (*protocol.ClipboardItem, error) {
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(rctx, b.xclipBin, "-selection", "clipboard", "-t", "TARGETS", "-o").Output()
	if err != nil {
		return nil, nil
	}
	types := parseTypeLines(string(out))
	if len(types) == 0 {
		return nil, nil
	}
	if hasType(types, "x-kde-passwordManagerHint") {
		return nil, nil
	}

	if b.opts.SyncImages {
		for _, mime := range []string{"image/gif", "image/png", "image/jpeg", "image/webp"} {
			if hasType(types, mime) {
				data, err := b.xclipRead(rctx, mime, b.opts.MaxBytes)
				if err == nil && len(data) > 0 {
					return &protocol.ClipboardItem{Kind: protocol.KindImage, MIMEType: mime, Data: data}, nil
				}
			}
		}
	}

	if b.opts.SyncFiles && hasType(types, "text/uri-list") {
		raw, err := b.xclipRead(rctx, "text/uri-list", 64*1024)
		if err == nil && len(raw) > 0 {
			if item, ok := b.itemFromFileURIList(string(raw)); ok {
				return item, nil
			}
		}
	}

	for _, mime := range []string{"UTF8_STRING", "text/plain;charset=utf-8", "text/plain", "STRING"} {
		if hasType(types, mime) {
			data, err := b.xclipRead(rctx, mime, b.opts.MaxBytes)
			if err == nil && len(data) > 0 {
				return &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: data}, nil
			}
		}
	}
	return nil, nil
}

func (b *linuxBackend) xclipRead(ctx context.Context, mimeType string, maxBytes int) ([]byte, error) {
	cmd := exec.CommandContext(ctx, b.xclipBin, "-selection", "clipboard", "-t", mimeType, "-o")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, err := protocol.ReadLimited(stdout, maxBytes)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return data, nil
}

func (b *linuxBackend) writeX11(ctx context.Context, item *protocol.ClipboardItem) error {
	var mimeType string
	var payload []byte
	switch item.Kind {
	case protocol.KindText:
		mimeType = "UTF8_STRING"
		payload = item.Data
	case protocol.KindImage:
		mimeType = item.MIMEType
		if mimeType == "" {
			mimeType = "image/png"
		}
		payload = item.Data
	case protocol.KindFile:
		savedPath, err := SaveReceivedFile(b.opts.CacheDir, item.Filename, item.Data)
		if err != nil {
			return err
		}
		mimeType = "text/uri-list"
		payload = []byte(FormatFileURI(savedPath))
	default:
		return fmt.Errorf("unsupported clipboard kind: %s", item.Kind)
	}

	cmd := exec.CommandContext(ctx, b.xclipBin, "-selection", "clipboard", "-t", mimeType, "-i")
	cmd.Stdin = bytes.NewReader(payload)
	return cmd.Run()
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

func parseTypeLines(out string) []string {
	var res []string
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			res = append(res, t)
		}
	}
	return res
}

func hasType(types []string, target string) bool {
	for _, t := range types {
		if strings.EqualFold(t, target) {
			return true
		}
	}
	return false
}
