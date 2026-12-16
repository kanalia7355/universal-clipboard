package clipboard

import (
	"bytes"
	"encoding/hex"
	"os"
	"testing"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

func TestSavedTIFFDoesNotBecomeANewImage(t *testing.T) {
	if os.Getenv("UCLIP_TEST_DISPOSABLE_CLIPBOARD") != "1" {
		t.Skip("overwrites the macOS clipboard")
	}
	pixel, err := hex.DecodeString("49492a0008000000090000010400010000000100000001010400010000000100000002010300010000000800000003010300010000000100000006010300010000000100000011010400010000007a00000015010300010000000100000016010400010000000100000017010400010000000100000000000000ff")
	if err != nil {
		t.Fatal(err)
	}
	newBackend := func() Backend {
		b, err := New(Options{CacheDir: t.TempDir(), SyncImages: true, SyncFiles: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close() })
		return b
	}
	receiver, other := newBackend(), newBackend()
	file := &protocol.ClipboardItem{Kind: protocol.KindFile, Filename: "pixel.tiff", Data: pixel}
	for _, writer := range []Backend{receiver, other} {
		if err := writer.Write(t.Context(), file); err != nil {
			t.Fatal(err)
		}
		got, err := receiver.Read(t.Context())
		if err != nil || got == nil {
			t.Fatalf("reading TIFF returned %v, %v", got, err)
		}
		if writer == receiver {
			if got.Kind != protocol.KindFile || got.Filename != file.Filename || !bytes.Equal(got.Data, pixel) {
				t.Errorf("saved TIFF read back as %s %s, want the original file", got.Kind, got.MIMEType)
			}
		} else if got.Kind != protocol.KindImage || got.MIMEType != "image/png" || !bytes.HasPrefix(got.Data, []byte("\x89PNG\r\n\x1a\n")) {
			t.Errorf("TIFF from a different directory read as %s %s, want PNG image", got.Kind, got.MIMEType)
		}
	}
}
