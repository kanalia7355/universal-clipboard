package sync

import (
	"bytes"
	"context"
	"testing"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

func TestWindowsRemoteCRLFDoesNotEchoDuringLocalCopy(t *testing.T) {
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	var sent recordedCopies
	engine.AddTransport(&sent)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		engine.handleLocalEvent(ctx, clipboard.ChangeEvent{Item: &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("local")}})
		normalized := *item
		normalized.Data = bytes.ReplaceAll(item.Data, []byte("\r\n"), []byte("\n"))
		return backend.mockBackend.Write(ctx, &normalized)
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("hello\r\nworld")}
	if ok, err := engine.HandleRemoteItem(t.Context(), remote, false); !ok || err != nil {
		t.Fatalf("remote write returned %v, %v", ok, err)
	}
	if len(sent) != 1 || sent[0] != "local" {
		t.Errorf("published %q, want only the local copy", sent)
	}
}
