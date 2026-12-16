package sync

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type writeBackend struct {
	*mockBackend
	write func(context.Context, *protocol.ClipboardItem) error
}

func (b *writeBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	return b.write(ctx, item)
}

func TestFailedRemoteWriteCanBeRetried(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	engine.handleLocalEvent(ctx, clipboard.ChangeEvent{Item: &protocol.ClipboardItem{
		Kind: protocol.KindText, Data: []byte("original"),
	}})
	before := engine.Stats()
	updates, unsubscribe := engine.Subscribe()
	defer unsubscribe()

	checkOriginal := func() {
		t.Helper()
		if item := engine.Latest(); item == nil || string(item.Data) != "original" {
			t.Errorf("latest changed before a successful write: %v", item)
		}
		if stats := engine.Stats(); stats != before {
			t.Errorf("stats changed before a successful write: %+v", stats)
		}
		select {
		case item := <-updates:
			t.Errorf("subscriber received %q before a successful write", item.Data)
		default:
		}
	}
	busy := errors.New("clipboard busy")
	backend.write = func(context.Context, *protocol.ClipboardItem) error {
		checkOriginal()
		return busy
	}
	item := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("from phone")}
	item.Finalize("phone", "ios", "iPhone")
	if ok, err := engine.HandleRemoteItem(ctx, item, true); ok || !errors.Is(err, busy) {
		t.Fatalf("failed write returned %v, %v", ok, err)
	}
	checkOriginal()

	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		if err := backend.mockBackend.Write(ctx, item); err != nil {
			return err
		}
		engine.handleLocalEvent(ctx, <-backend.ch)
		return nil
	}
	if ok, err := engine.HandleRemoteItem(ctx, item, true); !ok || err != nil {
		t.Fatalf("retry returned %v, %v", ok, err)
	}
	if got := engine.Latest(); got == nil || got.ID != item.ID || backend.WriteCount() != 1 {
		t.Fatalf("retry left latest %v and %d writes", got, backend.WriteCount())
	}
	if stats := engine.Stats(); stats.ReceivedCount != 1 || stats.SentCount != before.SentCount || stats.SuppressedEchoes != 1 {
		t.Errorf("unexpected stats after retry and echo: %+v", stats)
	}
	if n := len(updates); n != 1 || (<-updates).ID != item.ID {
		t.Errorf("expected one notification for the retried item, got %d updates", n)
	}
}

func TestConcurrentRetryWaitsForFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &writeBackend{mockBackend: newMockBackend("test")}
		engine := NewEngine(config.Default(), backend, nil)
		busy := errors.New("clipboard busy")
		release := make(chan struct{})
		backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
			backend.write = backend.mockBackend.Write
			<-release
			return busy
		}
		push := func(wantApplied bool, wantErr error) {
			item := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("retry")}
			if ok, err := engine.HandleRemoteItem(t.Context(), item, false); ok != wantApplied || !errors.Is(err, wantErr) {
				t.Errorf("push returned (%v, %v), want (%v, %v)", ok, err, wantApplied, wantErr)
			}
		}
		go push(false, busy)
		synctest.Wait()
		go push(true, nil)
		synctest.Wait()
		if backend.WriteCount() != 0 {
			t.Error("second write started before the first finished")
		}
		close(release)
		synctest.Wait()
		if backend.WriteCount() != 1 || engine.Stats().ReceivedCount != 1 {
			t.Errorf("got %d writes and %d receives", backend.WriteCount(), engine.Stats().ReceivedCount)
		}
	})
}
