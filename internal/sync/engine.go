package sync

import (
	"bytes"
	"context"
	"errors"
	"log"
	"runtime"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

// Transport delivers outbound clipboard updates to peers or a relay.
type Transport interface {
	Name() string
	Publish(ctx context.Context, item *protocol.ClipboardItem) error
}

// Engine coordinates local clipboard monitoring, echo suppression,
// Apple Universal Clipboard revert protection, and multi-transport fan-out.
type Engine struct {
	cfg     *config.Config
	backend clipboard.Backend
	logger  *log.Logger

	remoteWrite       chan struct{}
	mu                sync.RWMutex
	pending           *pendingWrite
	lastSequence      uint64
	uncertainHash     string
	uncertainUntil    time.Time
	transports        []Transport
	subscribers       map[chan *protocol.ClipboardItem]struct{}
	latest            *protocol.ClipboardItem
	lastLocalHash     string
	lastAppliedHash   string
	lastAppliedAt     time.Time
	lastWasContinuity bool
	preContinuityHash string
	lastContinuityAt  time.Time
	stats             EngineStats
}

type writtenImageSource interface{ MatchesPNG(source, png string) bool }

type savedFileSource interface{ SavedFilename() string }

type pendingWrite struct {
	remote *protocol.ClipboardItem
	cache  savedFileSource
	images writtenImageSource
	echo   *protocol.ClipboardItem
	local  *protocol.ClipboardItem
}

// EngineStats tracks runtime metrics for `uclip status`.
type EngineStats struct {
	StartedAt        time.Time `json:"started_at"`
	SentCount        int64     `json:"sent_count"`
	ReceivedCount    int64     `json:"received_count"`
	ContinuityCount  int64     `json:"continuity_count"`
	SuppressedEchoes int64     `json:"suppressed_echoes"`
	LastSyncAt       time.Time `json:"last_sync_at,omitempty"`
	LastOrigin       string    `json:"last_origin,omitempty"`
	LastKind         string    `json:"last_kind,omitempty"`
	LastBytes        int       `json:"last_bytes,omitempty"`
}

// NewEngine creates a clipboard synchronization engine.
func NewEngine(cfg *config.Config, backend clipboard.Backend, logger *log.Logger) *Engine {
	if logger == nil {
		logger = log.Default()
	}
	return &Engine{
		cfg:         cfg,
		backend:     backend,
		logger:      logger,
		remoteWrite: make(chan struct{}, 1),
		subscribers: make(map[chan *protocol.ClipboardItem]struct{}),
		stats:       EngineStats{StartedAt: time.Now()},
	}
}

// Subscribe returns a channel that receives clipboard updates (used by /v1/ios/stream SSE).
func (e *Engine) Subscribe() (<-chan *protocol.ClipboardItem, func()) {
	ch := make(chan *protocol.ClipboardItem, 8)
	e.mu.Lock()
	e.subscribers[ch] = struct{}{}
	e.mu.Unlock()
	unsub := func() {
		e.mu.Lock()
		delete(e.subscribers, ch)
		e.mu.Unlock()
	}
	return ch, unsub
}

func (e *Engine) notifySubscribersLocked(item *protocol.ClipboardItem) {
	if item == nil {
		return
	}
	for ch := range e.subscribers {
		select {
		case ch <- item:
		default:
		}
	}
}

// AddTransport registers an outbound sync transport (mesh, relay, etc.).
func (e *Engine) AddTransport(t Transport) {
	e.mu.Lock()
	e.transports = append(e.transports, t)
	e.mu.Unlock()
}

// Latest returns the most recent synchronized clipboard item.
func (e *Engine) Latest() *protocol.ClipboardItem {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.latest == nil {
		return nil
	}
	cp := *e.latest
	cp.Data = append([]byte(nil), e.latest.Data...)
	return &cp
}

// Stats returns a snapshot of sync statistics.
func (e *Engine) Stats() EngineStats {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.stats
}

// BackendName returns the active OS clipboard backend name.
func (e *Engine) BackendName() string {
	return e.backend.Name()
}

// Run watches the local clipboard until ctx is canceled.
func (e *Engine) Run(ctx context.Context) error {
	// Seed initial clipboard hash so startup does not spuriously broadcast stale content.
	if initItem, err := e.backend.Read(ctx); err == nil && initItem != nil {
		initItem.Finalize(e.cfg.DeviceID, runtime.GOOS, e.cfg.DeviceName)
		e.mu.Lock()
		e.lastLocalHash = initItem.Hash
		e.latest = initItem
		e.mu.Unlock()
	}

	events, err := e.backend.Watch(ctx)
	if err != nil {
		return err
	}

	e.logger.Printf("watching local clipboard via %s", e.backend.Name())

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			e.handleLocalEvent(ctx, ev)
		}
	}
}

func (e *Engine) handleLocalEvent(ctx context.Context, ev clipboard.ChangeEvent) {
	item := ev.Item
	if item == nil {
		var err error
		ev, err = e.backend.Capture(ctx, e.backend.Read)
		item = ev.Item
		if err != nil {
			e.logger.Printf("clipboard read error: %v", err)
			return
		}
		if item == nil {
			return
		}
	}
	if len(item.Data) == 0 {
		return
	}

	e.finalizeLocal(item)

	e.mu.Lock()
	if !e.acceptSnapshotLocked(ev.Sequence) {
		e.mu.Unlock()
		return
	}
	// 1. Suppress echo of an item we just applied from a remote peer.
	if e.consumeUncertainEchoLocked(item) {
		e.mu.Unlock()
		return
	}
	if p := e.pending; p != nil {
		if p.matches(item) {
			p.echo = item
			p.local = nil
			e.mu.Unlock()
			return
		}
		if p.echo != nil {
			e.stats.SuppressedEchoes++
			e.lastLocalHash = p.echo.Hash
			e.lastAppliedHash = ""
			e.lastWasContinuity = false
			e.pending = nil
		} else {
			p.local = item
		}
	}
	if item.Hash == e.lastAppliedHash && time.Since(e.lastAppliedAt) < 15*time.Second {
		e.stats.SuppressedEchoes++
		e.mu.Unlock()
		return
	}
	// 2. Suppress exact duplicate of the current local clipboard.
	if item.Hash == e.lastLocalHash {
		e.mu.Unlock()
		return
	}
	// 3. Guard against Apple Universal Clipboard's ~2-minute automatic pasteboard reversion:
	// When iOS copies B, macOS exposes B via com.apple.is-remote-clipboard, and ~2 min later
	// macOS may automatically revert NSPasteboard back to the old local Mac clipboard A.
	if e.lastWasContinuity && !item.ViaContinuity &&
		e.preContinuityHash != "" && item.Hash == e.preContinuityHash &&
		time.Since(e.lastContinuityAt) < 5*time.Minute {
		e.logger.Printf("ignoring Apple Universal Clipboard expiration revert to previous local hash %.8s", item.Hash)
		e.lastWasContinuity = false
		e.lastLocalHash = item.Hash
		e.mu.Unlock()
		return
	}

	e.recordLocalLocked(item)
	transports := append([]Transport(nil), e.transports...)
	e.mu.Unlock()

	src := "local"
	if item.ViaContinuity {
		src = "iOS/Continuity"
	}
	e.logger.Printf("captured %s clipboard [%s %s, %d bytes, hash %.8s] -> broadcasting to %d transport(s)",
		src, item.Kind, item.MIMEType, len(item.Data), item.Hash, len(transports))

	e.broadcast(ctx, transports, item)
}

func (e *Engine) finalizeLocal(item *protocol.ClipboardItem) {
	originOS := runtime.GOOS
	originName := e.cfg.DeviceName
	if item.ViaContinuity {
		originOS = "ios"
		originName = e.cfg.DeviceName + " (via Apple Universal Clipboard)"
	}
	item.Finalize(e.cfg.DeviceID, originOS, originName)
}

func (e *Engine) recordLocalLocked(item *protocol.ClipboardItem) {
	prevHash := e.lastLocalHash
	e.lastLocalHash = item.Hash
	// After a new local copy, copying the preceding remote text again is
	// intentional. It can no longer be an echo of our current selection.
	e.lastAppliedHash = ""
	if item.ViaContinuity {
		e.preContinuityHash = prevHash
		e.lastWasContinuity = true
		e.lastContinuityAt = time.Now()
		e.stats.ContinuityCount++
	} else {
		e.lastWasContinuity = false
		e.preContinuityHash = ""
	}
	e.latest = item
	e.notifySubscribersLocked(item)
	e.stats.SentCount++
	e.stats.LastSyncAt = time.Now()
	e.stats.LastOrigin = item.OriginName
	e.stats.LastKind = string(item.Kind)
	e.stats.LastBytes = len(item.Data)
}

// HandleRemoteItem validates and applies an incoming clipboard update from a peer, relay, or iOS client.
// If rebroadcast is true (e.g. direct iOS HTTP push), it also fans out to other peers.
func (e *Engine) HandleRemoteItem(ctx context.Context, item *protocol.ClipboardItem, rebroadcast bool) (bool, error) {
	applied, local, err := e.applyRemoteItem(ctx, item)
	if err != nil && ctx.Err() == nil {
		e.logger.Printf("clipboard write error: %v", err)
	}
	if local != nil {
		go e.broadcastLatest(context.WithoutCancel(ctx), local)
	}
	if !applied {
		return false, err
	}

	e.logger.Printf("applied remote clipboard from %s (%s) [%s %s, %d bytes, hash %.8s]",
		item.OriginName, item.OriginOS, item.Kind, item.MIMEType, len(item.Data), item.Hash)

	if rebroadcast && local == nil {
		e.broadcastLatest(ctx, item)
	}
	return true, nil
}

func (e *Engine) broadcastLatest(ctx context.Context, item *protocol.ClipboardItem) {
	e.mu.RLock()
	var transports []Transport
	if e.latest == item {
		transports = append(transports, e.transports...)
	}
	e.mu.RUnlock()
	e.broadcast(ctx, transports, item)
}

func (e *Engine) applyRemoteItem(ctx context.Context, item *protocol.ClipboardItem) (applied bool, local *protocol.ClipboardItem, err error) {
	if item == nil || len(item.Data) == 0 || (item.OriginID != "" && item.OriginID == e.cfg.DeviceID) {
		return false, nil, nil
	}
	select {
	case e.remoteWrite <- struct{}{}:
		defer func() { <-e.remoteWrite }()
	case <-ctx.Done():
		return false, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	if item.Hash == "" {
		item.Hash = protocol.ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
	}

	e.mu.Lock()
	if item.Hash == e.lastLocalHash || item.Hash == e.lastAppliedHash {
		e.mu.Unlock()
		return false, nil, nil
	}
	// Reject stale out-of-order updates (allow 500ms clock skew tolerance)
	if e.latest != nil && item.Timestamp > 0 && e.latest.Timestamp > 0 &&
		item.Timestamp+int64(500*time.Millisecond) < e.latest.Timestamp {
		e.mu.Unlock()
		return false, nil, nil
	}

	previous := e.latest
	cache, _ := e.backend.(savedFileSource)
	images, _ := e.backend.(writtenImageSource)
	p := &pendingWrite{remote: item, cache: cache, images: images}
	e.pending = p
	e.mu.Unlock()

	var readback clipboard.ChangeEvent
	defer func() { local = e.finishRemoteWrite(item, previous, applied, err, readback) }()
	if err := e.backend.Write(ctx, item); err != nil {
		return false, nil, err
	}
	e.mu.RLock()
	needsReadback := p.local != nil
	e.mu.RUnlock()
	if needsReadback {
		readback = e.readClipboard(ctx)
	}
	return true, nil, nil
}

func (p *pendingWrite) matches(current *protocol.ClipboardItem) bool {
	if current.Hash == p.remote.Hash {
		return true
	}
	if p.remote.Kind == protocol.KindImage && current.Kind == protocol.KindImage && p.images != nil {
		return p.images.MatchesPNG(p.remote.Hash, current.Hash)
	}
	if runtime.GOOS == "windows" && p.remote.Kind == protocol.KindText && current.Kind == protocol.KindText {
		return bytes.Equal(current.Data, bytes.ReplaceAll(p.remote.Data, []byte("\r\n"), []byte("\n")))
	}
	if p.remote.Kind != protocol.KindFile || !bytes.Equal(current.Data, p.remote.Data) {
		return false
	}
	if current.Kind == protocol.KindImage {
		return clipboard.IsDirectImageExt(p.remote.Filename)
	}
	if current.Kind != protocol.KindFile {
		return false
	}
	if p.cache != nil {
		return current.Filename == p.cache.SavedFilename()
	}
	return current.Filename == clipboard.SanitizeFilename(p.remote.Filename)
}

func echoIdentity(item *protocol.ClipboardItem, filename string) string {
	if item.Kind == protocol.KindFile {
		return protocol.ComputeHash(item.Kind, "", filename, item.Data)
	}
	return item.Hash
}

func (e *Engine) consumeUncertainEchoLocked(item *protocol.ClipboardItem) bool {
	hash := e.uncertainHash
	e.uncertainHash = ""
	if hash == "" || time.Now().After(e.uncertainUntil) {
		return false
	}
	images, _ := e.backend.(writtenImageSource)
	if echoIdentity(item, item.Filename) != hash && (images == nil || !images.MatchesPNG(hash, item.Hash)) {
		return false
	}
	e.observeInterruptedWriteLocked()
	return true
}

func (e *Engine) observeInterruptedWriteLocked() {
	e.lastLocalHash = ""
	e.lastAppliedHash = ""
	e.lastWasContinuity = false
	e.stats.SuppressedEchoes++
}

func (e *Engine) acceptSnapshotLocked(sequence uint64) bool {
	if sequence == 0 {
		return true
	}
	if sequence <= e.lastSequence {
		return false
	}
	e.lastSequence = sequence
	return true
}

func (e *Engine) readClipboard(ctx context.Context) clipboard.ChangeEvent {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	ev, err := e.backend.Capture(ctx, e.backend.Read)
	if err != nil || ev.Item == nil || len(ev.Item.Data) == 0 {
		return clipboard.ChangeEvent{}
	}
	e.finalizeLocal(ev.Item)
	return ev
}

func (e *Engine) finishRemoteWrite(item, previous *protocol.ClipboardItem, applied bool, err error, readback clipboard.ChangeEvent) *protocol.ClipboardItem {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.pending
	e.pending = nil
	if !applied {
		if errors.Is(err, clipboard.ErrWriteUncertain) && p != nil {
			if p.echo != nil {
				e.observeInterruptedWriteLocked()
				return nil
			}
			filename := item.Filename
			if item.Kind == protocol.KindFile && p.cache != nil {
				filename = p.cache.SavedFilename()
			}
			e.uncertainHash = echoIdentity(item, filename)
			e.uncertainUntil = time.Now().Add(15 * time.Second)
			return nil
		}
		if err != nil && p != nil && p.echo != nil && p.echo.Hash != e.lastLocalHash {
			e.recordLocalLocked(p.echo)
			return p.echo
		}
		return nil
	}
	e.uncertainHash = ""
	e.stats.ReceivedCount++
	echoHash := ""
	if p != nil && p.echo != nil {
		e.stats.SuppressedEchoes++
		echoHash = p.echo.Hash
	}
	var local *protocol.ClipboardItem
	if current := readback.Item; current != nil && e.acceptSnapshotLocked(readback.Sequence) {
		if p != nil && p.matches(current) {
			e.recordRemoteLocked(item, current.Hash)
			return nil
		}
		local = current
	} else if p == nil {
		return nil
	} else if p.local == nil {
		e.recordRemoteLocked(item, echoHash)
		return nil
	} else {
		local = p.local
	}
	if e.latest != previous && e.lastLocalHash == local.Hash {
		return nil
	}
	e.lastLocalHash = item.Hash
	e.recordLocalLocked(local)
	return local
}

func (e *Engine) recordRemoteLocked(item *protocol.ClipboardItem, echoHash string) {
	e.lastAppliedHash = item.Hash
	e.lastAppliedAt = time.Now()
	e.lastLocalHash = item.Hash
	if echoHash != "" {
		e.lastLocalHash = echoHash
	}
	e.lastWasContinuity = false
	e.latest = item
	e.notifySubscribersLocked(item)
	e.stats.LastSyncAt = e.lastAppliedAt
	e.stats.LastOrigin = item.OriginName
	e.stats.LastKind = string(item.Kind)
	e.stats.LastBytes = len(item.Data)
}

func (e *Engine) broadcast(ctx context.Context, transports []Transport, item *protocol.ClipboardItem) {
	var wg sync.WaitGroup
	for _, t := range transports {
		wg.Add(1)
		go func(tr Transport) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			if err := tr.Publish(pctx, item); err != nil {
				e.logger.Printf("transport %s publish error: %v", tr.Name(), err)
			}
		}(t)
	}
	wg.Wait()
}
