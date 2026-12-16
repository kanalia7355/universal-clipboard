package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type writeBackend struct {
	clipboard.FileCache
	clipboard.ImageWrite
	*mockBackend
	beforeRead func()
	write      func(context.Context, *protocol.ClipboardItem) error
}

func (b *writeBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	if b.beforeRead != nil {
		b.beforeRead()
	}
	return b.mockBackend.Read(ctx)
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
	sent := make(recordedCopies, 8)
	engine.AddTransport(sent)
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
		sent.expect(t)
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
	sent.expect(t, "from phone")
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

type recordedCopies chan string

func (r recordedCopies) Name() string { return "recorder" }

func (r recordedCopies) Publish(ctx context.Context, item *protocol.ClipboardItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r <- string(item.Data)
	return nil
}

func (r recordedCopies) expect(t *testing.T, want ...string) {
	t.Helper()
	for _, expected := range want {
		select {
		case got := <-r:
			if got != expected {
				t.Fatalf("published %q, want %q", got, expected)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing publication of %q", expected)
		}
	}
	select {
	case extra := <-r:
		t.Fatalf("unexpected publication of %q", extra)
	default:
	}
}

func TestNewLocalCopyDuringRemoteWriteStaysCurrent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		echo   bool
		recopy bool
	}{
		{"after watcher echo", true, true},
		{"without watcher echo", false, false},
		{"repeat without watcher echo", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			backend := &writeBackend{mockBackend: newMockBackend("test")}
			engine := NewEngine(config.Default(), backend, nil)
			local := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("local")}
			if tc.recopy {
				backend.SimulateUserCopy(local)
				engine.handleLocalEvent(ctx, <-backend.ch)
			}
			sent := make(recordedCopies, 8)
			engine.AddTransport(sent)
			updates, unsubscribe := engine.Subscribe()
			defer unsubscribe()

			backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
				if err := backend.mockBackend.Write(ctx, item); err != nil {
					return err
				}
				if event := <-backend.ch; tc.echo {
					engine.handleLocalEvent(ctx, event)
				}
				backend.SimulateUserCopy(local)
				engine.handleLocalEvent(ctx, <-backend.ch)
				return nil
			}
			remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
			remote.Finalize("phone", "ios", "iPhone")
			if ok, err := engine.HandleRemoteItem(ctx, remote, true); !ok || err != nil {
				t.Fatalf("remote write returned %v, %v", ok, err)
			}
			if item := engine.Latest(); item == nil || string(item.Data) != "local" {
				t.Errorf("latest = %v, want the newer local copy", item)
			}
			if n := len(updates); n != 1 || string((<-updates).Data) != "local" {
				t.Errorf("want only the newer local copy, got %d updates", n)
			}
			sent.expect(t, "local")
			if stats := engine.Stats(); stats.ReceivedCount != 1 || stats.LastOrigin == remote.OriginName {
				t.Errorf("unexpected stats after local copy: %+v", stats)
			}
			backend.write = backend.mockBackend.Write
			if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil {
				t.Fatalf("repeating the remote copy returned %v, %v", ok, err)
			}
		})
	}
}

func TestRemoteWriteLandsAfterLocalCopy(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("local")})
		engine.handleLocalEvent(ctx, <-backend.ch)
		return backend.mockBackend.Write(ctx, item)
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
	remote.Finalize("phone", "ios", "iPhone")
	if ok, err := engine.HandleRemoteItem(ctx, remote, true); !ok || err != nil {
		t.Fatalf("remote write returned %v, %v", ok, err)
	}
	if got := engine.Latest(); got == nil || got.ID != remote.ID {
		t.Errorf("latest = %v, want remote item", got)
	}
	engine.handleLocalEvent(ctx, <-backend.ch)
	if stats := engine.Stats(); stats.SentCount != 1 || stats.ReceivedCount != 1 || stats.SuppressedEchoes != 1 {
		t.Errorf("unexpected stats after delayed echo: %+v", stats)
	}
}

func TestRecoveredWritePanicDoesNotSuppressLocalCopy(t *testing.T) {
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	backend.write = func(context.Context, *protocol.ClipboardItem) error {
		panic("backend failed")
	}
	func() {
		defer func() {
			if recover() != "backend failed" {
				t.Fatal("expected backend panic")
			}
		}()
		engine.HandleRemoteItem(t.Context(), &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("copy")}, false)
	}()
	backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("copy")})
	engine.handleLocalEvent(t.Context(), <-backend.ch)
	if stats := engine.Stats(); stats.SentCount != 1 || stats.ReceivedCount != 0 {
		t.Errorf("unexpected stats after recovered panic: %+v", stats)
	}
}

func TestClipboardReadDuringRemoteWritePreservesUnseenLocalCopy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	sent := make(recordedCopies, 8)
	engine.AddTransport(sent)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		if err := backend.mockBackend.Write(ctx, item); err != nil {
			return err
		}
		<-backend.ch
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
		engine.handleLocalEvent(ctx, <-backend.ch)
		return nil
	}
	backend.beforeRead = func() {
		backend.beforeRead = nil
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("second")})
		engine.handleLocalEvent(t.Context(), <-backend.ch)
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("newest")})
		<-backend.ch
		cancel()
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
	if ok, err := engine.HandleRemoteItem(ctx, remote, true); !ok || err != nil {
		t.Fatalf("remote write returned %v, %v", ok, err)
	}
	if got := engine.Latest(); got == nil || string(got.Data) != "newest" {
		t.Errorf("latest = %v, want newest", got)
	}
	sent.expect(t, "first", "second", "newest")
}

func TestQueuedEchoCannotDiscardNewerReadback(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	sent := make(recordedCopies, 8)
	engine.AddTransport(sent)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
		engine.handleLocalEvent(ctx, <-backend.ch)
		if err := backend.mockBackend.Write(ctx, item); err != nil {
			return err
		}
		<-backend.ch
		echo, err := backend.Capture(ctx, backend.Read)
		if err != nil {
			return err
		}
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("newest")})
		<-backend.ch
		backend.beforeRead = func() {
			engine.handleLocalEvent(ctx, echo)
		}
		return nil
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
	remote.Finalize("phone", "ios", "iPhone")
	if ok, err := engine.HandleRemoteItem(ctx, remote, true); !ok || err != nil {
		t.Fatalf("remote write returned %v, %v", ok, err)
	}
	if got := engine.Latest(); got == nil || string(got.Data) != "newest" {
		t.Errorf("latest = %v, want newest", got)
	}
	sent.expect(t, "first", "newest")
}

func TestQueuedLocalCopyCannotReplaceNewerReadback(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	sent := make(recordedCopies, 8)
	engine.AddTransport(sent)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		if err := backend.mockBackend.Write(ctx, item); err != nil {
			return err
		}
		<-backend.ch
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
		engine.handleLocalEvent(ctx, <-backend.ch)
		return nil
	}
	backend.beforeRead = func() {
		backend.beforeRead = nil
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("queued")})
		backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("newest")})
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
	if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil {
		t.Fatalf("remote write returned %v, %v", ok, err)
	}
	engine.handleLocalEvent(ctx, <-backend.ch)
	if got := engine.Latest(); got == nil || string(got.Data) != "newest" {
		t.Errorf("latest = %v, want newest", got)
	}
	sent.expect(t, "first", "newest")
}

func TestRemoteFileReadback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		filename  string
		collision bool
		wantLocal bool
	}{
		{"sanitized name", "", false, false},
		{"existing cache entry", "", true, false},
		{"different file with identical bytes", "another.pdf", false, true},
		{"numbered local copy", "r_sum_-1.pdf", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx := t.Context()
			backend := &writeBackend{mockBackend: newMockBackend("test")}
			engine := NewEngine(config.Default(), backend, nil)
			sent := make(recordedCopies, 8)
			engine.AddTransport(sent)
			backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
				backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("local")})
				engine.handleLocalEvent(ctx, <-backend.ch)
				if tc.collision {
					if _, err := backend.Save(dir, item.Filename, item.Data); err != nil {
						return err
					}
				}
				path, err := backend.Save(dir, item.Filename, item.Data)
				if err != nil {
					return err
				}
				saved := *item
				saved.Filename = filepath.Base(path)
				if tc.wantLocal {
					saved.Filename = tc.filename
				}
				return backend.mockBackend.Write(ctx, &saved)
			}
			remote := &protocol.ClipboardItem{Kind: protocol.KindFile, Filename: "résumé.pdf", Data: []byte("pdf")}
			if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil {
				t.Fatalf("remote write returned %v, %v", ok, err)
			}
			engine.handleLocalEvent(ctx, <-backend.ch)
			if tc.wantLocal {
				sent.expect(t, "local", "pdf")
				if engine.Latest().Filename != tc.filename {
					t.Errorf("missing local file %q", tc.filename)
				}
			} else {
				sent.expect(t, "local")
			}
		})
	}
}

func TestSlowWatcherSnapshotCannotOvertakeReadback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		backend := &writeBackend{mockBackend: newMockBackend("test")}
		engine := NewEngine(config.Default(), backend, nil)
		release := make(chan struct{})
		snapshot := make(chan clipboard.ChangeEvent, 1)
		backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
			if err := backend.mockBackend.Write(ctx, item); err != nil {
				return err
			}
			<-backend.ch
			backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
			engine.handleLocalEvent(ctx, <-backend.ch)
			backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("older")})
			<-backend.ch
			captured := make(chan struct{})
			go func() {
				ev, _ := backend.Capture(ctx, func(ctx context.Context) (*protocol.ClipboardItem, error) {
					item, err := backend.Read(ctx)
					close(captured)
					<-release
					return item, err
				})
				snapshot <- ev
			}()
			<-captured
			backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("newest")})
			<-backend.ch
			return nil
		}
		go func() {
			remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}
			if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil {
				t.Errorf("remote write returned %v, %v", ok, err)
			}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
		engine.handleLocalEvent(ctx, <-snapshot)
		if got := engine.Latest(); got == nil || string(got.Data) != "newest" {
			t.Errorf("older snapshot replaced newest: %v", got)
		}
	})
}

func TestConvertedRemoteImageDoesNotEcho(t *testing.T) {
	for _, tc := range []struct {
		name string
		read string
	}{
		{"converted remote image", "converted"},
		{"new local image", "different"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			backend := &writeBackend{mockBackend: newMockBackend("test")}
			engine := NewEngine(config.Default(), backend, nil)
			sent := make(recordedCopies, 8)
			engine.AddTransport(sent)
			backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
				backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
				engine.handleLocalEvent(ctx, <-backend.ch)
				backend.RecordPNG(item.Hash, []byte("converted"))
				return backend.mockBackend.Write(ctx, &protocol.ClipboardItem{
					Kind: protocol.KindImage, MIMEType: "image/png", Data: []byte(tc.read),
				})
			}
			remote := &protocol.ClipboardItem{Kind: protocol.KindImage, MIMEType: "image/webp", Data: []byte("webp")}
			remote.Finalize("phone", "ios", "iPhone")
			if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil {
				t.Fatalf("remote write returned %v, %v", ok, err)
			}
			engine.handleLocalEvent(ctx, <-backend.ch)
			if tc.read == "converted" {
				sent.expect(t, "first")
				if engine.Latest().ID != remote.ID {
					t.Errorf("converted image echoed, latest %v", engine.Latest())
				}
			} else {
				sent.expect(t, "first", "different")
				if string(engine.Latest().Data) != "different" {
					t.Errorf("new local image lost, latest %v", engine.Latest())
				}
			}
		})
	}
}

func TestMatchingLocalCopySurvivesRejectedRemoteWrite(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	sent := make(recordedCopies, 8)
	engine.AddTransport(sent)
	updates, unsubscribe := engine.Subscribe()
	defer unsubscribe()
	busy := errors.New("clipboard busy")
	backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("same")})
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		engine.handleLocalEvent(ctx, <-backend.ch)
		return busy
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("same")}
	remote.Finalize("phone", "ios", "iPhone")
	if ok, err := engine.HandleRemoteItem(ctx, remote, false); ok || !errors.Is(err, busy) {
		t.Fatalf("failed write returned %v, %v", ok, err)
	}
	if got := engine.Latest(); got == nil || got.OriginID != engine.cfg.DeviceID || string(got.Data) != "same" {
		t.Fatalf("lost local copy: %v", got)
	}
	if len(updates) != 1 || (<-updates).OriginID != engine.cfg.DeviceID || engine.Stats().ReceivedCount != 0 {
		t.Fatal("expected only the local copy")
	}
	sent.expect(t, "same")
}

type slowPublication struct {
	started chan struct{}
	release chan struct{}
}

func (s slowPublication) Name() string { return "slow" }

func (s slowPublication) Publish(ctx context.Context, item *protocol.ClipboardItem) error {
	if string(item.Data) == "newest" {
		close(s.started)
		<-s.release
	}
	return nil
}

func TestRemoteAcknowledgmentDoesNotWaitForLocalPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		backend := &writeBackend{mockBackend: newMockBackend("test")}
		engine := NewEngine(config.Default(), backend, nil)
		slow := slowPublication{make(chan struct{}), make(chan struct{})}
		engine.AddTransport(slow)
		backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
			backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("first")})
			engine.handleLocalEvent(ctx, <-backend.ch)
			backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("newest")})
			<-backend.ch
			return nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if ok, err := engine.HandleRemoteItem(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("remote")}, false); !ok || err != nil {
				t.Errorf("remote write returned %v, %v", ok, err)
			}
		}()
		synctest.Wait()
		defer close(slow.release)
		select {
		case <-slow.started:
		default:
			t.Fatal("newest local copy was never published")
		}
		select {
		case <-done:
		default:
			t.Fatal("remote acknowledgment blocked on a slow peer")
		}
	})
}

func TestInterruptedWriteSuppressesLateEchoButAllowsRetry(t *testing.T) {
	ctx := t.Context()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	updates, unsubscribe := engine.Subscribe()
	defer unsubscribe()
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		if err := backend.mockBackend.Write(ctx, item); err != nil {
			return err
		}
		return clipboard.ErrWriteUncertain
	}
	remote := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("late")}
	remote.Finalize("phone", "ios", "iPhone")
	if ok, err := engine.HandleRemoteItem(ctx, remote, false); ok || !errors.Is(err, clipboard.ErrWriteUncertain) {
		t.Fatalf("interrupted write returned %v, %v", ok, err)
	}
	engine.handleLocalEvent(ctx, <-backend.ch)
	if engine.Latest() != nil || len(updates) != 0 || engine.Stats().ReceivedCount != 0 || engine.Stats().SentCount != 0 {
		t.Fatal("late echo from an interrupted write was treated as a clipboard update")
	}
	backend.write = backend.mockBackend.Write
	if ok, err := engine.HandleRemoteItem(ctx, remote, false); !ok || err != nil || backend.WriteCount() != 2 {
		t.Fatalf("retry returned %v, %v after %d writes", ok, err, backend.WriteCount())
	}
}

func TestInterruptedWriteAllowsPreviousCopy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		early, remote bool
	}{
		{"local copy after late echo", false, false},
		{"remote copy after late echo", false, true},
		{"local copy after early echo", true, false},
		{"remote copy after early echo", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			backend := &writeBackend{mockBackend: newMockBackend("test")}
			engine := NewEngine(config.Default(), backend, nil)
			backend.write = backend.mockBackend.Write
			previous := &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("previous")}
			if ok, err := engine.HandleRemoteItem(ctx, previous, false); !ok || err != nil {
				t.Fatalf("initial write returned %v, %v", ok, err)
			}
			engine.handleLocalEvent(ctx, <-backend.ch)
			updates, unsubscribe := engine.Subscribe()
			defer unsubscribe()
			backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
				if err := backend.mockBackend.Write(ctx, item); err != nil {
					return err
				}
				if tc.early {
					engine.handleLocalEvent(ctx, <-backend.ch)
				}
				return clipboard.ErrWriteUncertain
			}
			if ok, err := engine.HandleRemoteItem(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("interrupted")}, false); ok || !errors.Is(err, clipboard.ErrWriteUncertain) {
				t.Fatalf("interrupted write returned %v, %v", ok, err)
			}
			if !tc.early {
				engine.handleLocalEvent(ctx, <-backend.ch)
			}
			if tc.remote {
				backend.write = backend.mockBackend.Write
				if ok, err := engine.HandleRemoteItem(ctx, previous, false); !ok || err != nil {
					t.Fatalf("reapplying previous text returned %v, %v", ok, err)
				}
			} else {
				backend.SimulateUserCopy(&protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("previous")})
				engine.handleLocalEvent(ctx, <-backend.ch)
			}
			if len(updates) != 1 || string((<-updates).Data) != "previous" {
				t.Fatal("expected exactly one update for the repeated text")
			}
		})
	}
}

func TestInterruptedFileWriteRecognizesSavedName(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	backend := &writeBackend{mockBackend: newMockBackend("test")}
	engine := NewEngine(config.Default(), backend, nil)
	backend.write = func(ctx context.Context, item *protocol.ClipboardItem) error {
		path, err := backend.Save(dir, item.Filename, item.Data)
		if err != nil {
			return err
		}
		backend.SimulateUserCopy(&protocol.ClipboardItem{
			Kind: protocol.KindFile, Filename: filepath.Base(path), MIMEType: "application/pdf", Data: item.Data,
		})
		return clipboard.ErrWriteUncertain
	}
	file := &protocol.ClipboardItem{Kind: protocol.KindFile, Filename: "résumé.pdf", Data: []byte("pdf")}
	if ok, err := engine.HandleRemoteItem(ctx, file, false); ok || !errors.Is(err, clipboard.ErrWriteUncertain) {
		t.Fatalf("interrupted file write returned %v, %v", ok, err)
	}
	engine.handleLocalEvent(ctx, <-backend.ch)
	if engine.Latest() != nil || engine.Stats().SentCount != 0 {
		t.Fatal("published the renamed file after an interrupted write")
	}
}
