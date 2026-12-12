package clipboard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd": "passwd",
		"my photo (1).png": "my photo _1_.png",
		"   ":              "clipboard-file",
		"..":               "clipboard-file",
		"clip.mp4":         "clip.mp4",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFileURIRoundTrip(t *testing.T) {
	orig := "/tmp/uclip test/video #1.mp4"
	formatted := FormatFileURI(orig)
	parsed := ParseFileURIList(formatted)
	if len(parsed) != 1 || parsed[0] != orig {
		t.Fatalf("URI round-trip failed: formatted=%q parsed=%v", formatted, parsed)
	}
}

func TestGuessImageMIME(t *testing.T) {
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}
	if got := GuessImageMIME("unknown", pngHeader); got != "image/png" {
		t.Fatalf("expected image/png, got %q", got)
	}
	jpgHeader := []byte{0xff, 0xd8, 0xff, 0xe0}
	if got := GuessImageMIME("", jpgHeader); got != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", got)
	}
	gifHeader := []byte("GIF89a......")
	if got := GuessImageMIME("", gifHeader); got != "image/gif" {
		t.Fatalf("expected image/gif, got %q", got)
	}
}

func TestSaveReceivedFile(t *testing.T) {
	dir := t.TempDir()
	p1, err := SaveReceivedFile(dir, "../secret/clip.mp4", []byte("video-bytes"))
	if err != nil {
		t.Fatalf("SaveReceivedFile: %v", err)
	}
	if filepath.Dir(p1) != dir {
		t.Fatalf("file escaped cache dir: %s", p1)
	}
	got, err := os.ReadFile(p1)
	if err != nil || string(got) != "video-bytes" {
		t.Fatalf("read back mismatch: %q %v", got, err)
	}
}
