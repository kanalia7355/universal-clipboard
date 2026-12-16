package clipboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

// Options configures platform clipboard backends.
type Options struct {
	ServeCopy       bool // Own the Linux selection for one-shot copy commands.
	MaxBytes        int
	SyncImages      bool
	SyncFiles       bool
	SyncRemoteApple bool
	PollInterval    time.Duration
	CacheDir        string
}

// ChangeEvent notifies the sync engine when the local clipboard changed.
type ChangeEvent struct {
	// Item may be pre-populated by polling backends (e.g. macOS) or nil for trigger-only backends (Wayland).
	Item     *protocol.ClipboardItem
	Sequence uint64
}

type Snapshots struct {
	once     sync.Once
	reading  chan struct{}
	sequence atomic.Uint64
}

func (s *Snapshots) NewChangeEvent(item *protocol.ClipboardItem) ChangeEvent {
	return ChangeEvent{Item: item, Sequence: s.sequence.Add(1)}
}

func (s *Snapshots) Capture(ctx context.Context, read func(context.Context) (*protocol.ClipboardItem, error)) (ChangeEvent, error) {
	s.once.Do(func() { s.reading = make(chan struct{}, 1) })
	select {
	case s.reading <- struct{}{}:
		defer func() { <-s.reading }()
	case <-ctx.Done():
		return ChangeEvent{}, ctx.Err()
	}
	item, err := read(ctx)
	if err != nil || item == nil {
		return ChangeEvent{}, err
	}
	return s.NewChangeEvent(item), nil
}

var ErrWriteUncertain = errors.New("clipboard write outcome unknown")

// Backend abstracts OS clipboard read/write/watch operations.
type Backend interface {
	Name() string
	Capture(context.Context, func(context.Context) (*protocol.ClipboardItem, error)) (ChangeEvent, error)
	Read(ctx context.Context) (*protocol.ClipboardItem, error)
	Write(ctx context.Context, item *protocol.ClipboardItem) error
	Watch(ctx context.Context) (<-chan ChangeEvent, error)
	Close() error
}

// SanitizeFilename returns a safe base filename for saving received media files.
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	name = filepath.Base(name)
	if name == "" || name == "." || name == "/" || name == ".." {
		return "clipboard-file"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '-', r == '_', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return "clipboard-file"
	}
	return out
}

type ImageWrite struct {
	converted atomic.Pointer[imageHashes]
}

type imageHashes struct {
	source string
	png    string
}

func (w *ImageWrite) RecordPNG(source string, data []byte) {
	w.converted.Store(&imageHashes{source: source, png: protocol.ComputeHash(protocol.KindImage, "image/png", "", data)})
}

func (w *ImageWrite) MatchesPNG(source, png string) bool {
	hashes := w.converted.Load()
	return hashes != nil && hashes.source == source && hashes.png == png
}

type FileCache struct {
	lastPath atomic.Pointer[string]
}

func (c *FileCache) Save(dir, filename string, data []byte) (string, error) {
	c.lastPath.Store(nil)
	path, err := SaveReceivedFile(dir, filename, data)
	if err == nil {
		c.lastPath.Store(&path)
	}
	return path, err
}

func (c *FileCache) savedPath() string {
	if path := c.lastPath.Load(); path != nil {
		return *path
	}
	return ""
}

func (c *FileCache) SavedFilename() string {
	if path := c.savedPath(); path != "" {
		return filepath.Base(path)
	}
	return ""
}

// SaveReceivedFile writes an incoming clipboard file to cacheDir and prunes stale files.
func SaveReceivedFile(cacheDir, filename string, data []byte) (string, error) {
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "uclip-received")
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	safe := SanitizeFilename(filename)
	target := filepath.Join(cacheDir, safe)
	if _, err := os.Stat(target); err == nil {
		ext := filepath.Ext(safe)
		stem := strings.TrimSuffix(safe, ext)
		target = filepath.Join(cacheDir, fmt.Sprintf("%s-%d%s", stem, time.Now().UnixMilli()%100000, ext))
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return "", err
	}
	go pruneCacheDir(cacheDir, 25, 24*time.Hour)
	return target, nil
}

func pruneCacheDir(dir string, keepCount int, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileInfo struct {
		path    string
		modTime time.Time
	}
	var files []fileInfo
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
			continue
		}
		files = append(files, fileInfo{path: p, modTime: info.ModTime()})
	}
	if len(files) <= keepCount {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	for _, f := range files[keepCount:] {
		_ = os.Remove(f.path)
	}
}

// ParseFileURIList parses RFC 2483 text/uri-list entries and returns decoded local file paths.
func ParseFileURIList(raw string) []string {
	var paths []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Scheme != "file" {
			continue
		}
		p, err := url.PathUnescape(u.Path)
		if err != nil || p == "" {
			continue
		}
		paths = append(paths, p)
	}
	return paths
}

// FormatFileURI converts an absolute path into a text/uri-list entry.
func FormatFileURI(absPath string) string {
	u := url.URL{
		Scheme: "file",
		Path:   absPath,
	}
	return u.String() + "\r\n"
}

// GuessImageMIME detects common image formats by magic bytes or extension.
func GuessImageMIME(filename string, data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".heic", ".heif":
		return "image/heic"
	case ".tif", ".tiff":
		return "image/tiff"
	default:
		return ""
	}
}

// GuessFileMIME returns a MIME type for an arbitrary file.
func GuessFileMIME(filename string, data []byte) string {
	if img := GuessImageMIME(filename, data); img != "" {
		return img
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".m4a":
		return "audio/mp4"
	case ".pdf":
		return "application/pdf"
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return m
	}
	return "application/octet-stream"
}

// IsDirectImageExt reports whether a file extension should be synced as a pasteable image.
func IsDirectImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}
