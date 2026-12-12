package sync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

const inlineRelayThreshold = 64 * 1024 // Inline <= 64KiB packets inside SSE for single-RTT latency

// RelayServer is a zero-knowledge, in-memory E2EE clipboard relay hub.
// It stores only the latest encrypted envelope per room in RAM and fans out updates via SSE.
type RelayServer struct {
	maxPayloadBytes int
	logger          *log.Logger
	done            chan struct{}
	closeOnce       sync.Once

	mu    sync.RWMutex
	rooms map[string]*relayRoom
}

type relayRoom struct {
	authToken string
	latestID  string
	latestRaw []byte
	latestHdr *protocol.WireHeader
	subs      map[chan protocol.RelayNotice]string // channel -> deviceID
}

// NewRelayServer creates an in-memory E2EE relay server.
func NewRelayServer(maxPayloadBytes int, logger *log.Logger) *RelayServer {
	if maxPayloadBytes <= 0 {
		maxPayloadBytes = protocol.DefaultMaxPayloadBytes
	}
	if logger == nil {
		logger = log.Default()
	}
	return &RelayServer{
		maxPayloadBytes: maxPayloadBytes,
		logger:          logger,
		done:            make(chan struct{}),
		rooms:           make(map[string]*relayRoom),
	}
}

// Close terminates all active SSE streams so the HTTP server can shut down immediately.
func (s *RelayServer) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
	})
}

// Handler returns the HTTP handler for the relay server.
func (s *RelayServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/relay/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": Version})
	})
	mux.HandleFunc("/v1/relay/stream", s.handleStream)
	mux.HandleFunc("/v1/relay/publish", s.handlePublish)
	mux.HandleFunc("/v1/relay/latest", s.handleLatest)
	return mux
}

func (s *RelayServer) getOrCreateRoom(roomID, token string) (*relayRoom, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rm, exists := s.rooms[roomID]
	if !exists {
		rm = &relayRoom{
			authToken: token,
			subs:      make(map[chan protocol.RelayNotice]string),
		}
		s.rooms[roomID] = rm
		return rm, true
	}
	if rm.authToken != "" && rm.authToken != token {
		return nil, false
	}
	return rm, true
}

func (s *RelayServer) handleStream(w http.ResponseWriter, r *http.Request) {
	roomID := r.URL.Query().Get("room")
	if roomID == "" {
		roomID = "default"
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	deviceID := r.Header.Get("X-Device-ID")

	rm, ok := s.getOrCreateRoom(roomID, token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan protocol.RelayNotice, 16)
	s.mu.Lock()
	rm.subs[ch] = deviceID
	subCount := len(rm.subs)
	s.mu.Unlock()

	s.logger.Printf("relay: device %s joined room %.10s (%d connected)", deviceID, roomID, subCount)

	defer func() {
		s.mu.Lock()
		delete(rm.subs, ch)
		s.mu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case notice := <-ch:
			b, err := json.Marshal(notice)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: clip\ndata: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (s *RelayServer) handlePublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	roomID := r.URL.Query().Get("room")
	if roomID == "" {
		roomID = "default"
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

	rm, ok := s.getOrCreateRoom(roomID, token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	raw, err := protocol.ReadLimited(r.Body, s.maxPayloadBytes+(1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	hdr, err := protocol.PeekHeader(raw)
	if err != nil {
		http.Error(w, "invalid packet: "+err.Error(), http.StatusBadRequest)
		return
	}

	notice := protocol.RelayNotice{
		ID:        hdr.ID,
		Room:      roomID,
		OriginID:  hdr.OriginID,
		Timestamp: hdr.Timestamp,
		Size:      len(raw),
	}
	if len(raw) <= inlineRelayThreshold {
		notice.InlineB64 = base64.StdEncoding.EncodeToString(raw)
	}

	s.mu.Lock()
	rm.latestID = hdr.ID
	rm.latestRaw = raw
	rm.latestHdr = hdr
	for ch, subDev := range rm.subs {
		if subDev != "" && subDev == hdr.OriginID {
			continue
		}
		select {
		case ch <- notice:
		default:
			// Slow subscriber; drop stale notice so publisher never blocks.
		}
	}
	s.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (s *RelayServer) handleLatest(w http.ResponseWriter, r *http.Request) {
	roomID := r.URL.Query().Get("room")
	if roomID == "" {
		roomID = "default"
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

	s.mu.RLock()
	rm, exists := s.rooms[roomID]
	if !exists || (rm.authToken != "" && rm.authToken != token) {
		s.mu.RUnlock()
		if !exists {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	raw := rm.latestRaw
	s.mu.RUnlock()

	if len(raw) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(raw)
}

// RelayTransport connects a uclip daemon to a remote RelayServer over HTTP+SSE.
type RelayTransport struct {
	cfg        *config.Config
	engine     *Engine
	cipher     *protocol.Cipher
	relayURL   string
	roomID     string
	httpClient *http.Client
	streamHTTP *http.Client
	logger     *log.Logger
}

// NewRelayTransport creates a relay client transport.
func NewRelayTransport(cfg *config.Config, engine *Engine, cipher *protocol.Cipher, logger *log.Logger) *RelayTransport {
	if logger == nil {
		logger = log.Default()
	}
	room := cfg.Room
	if cipher != nil {
		room = cipher.RoomID()
	}
	if room == "" {
		room = "default"
	}
	return &RelayTransport{
		cfg:      cfg,
		engine:   engine,
		cipher:   cipher,
		relayURL: strings.TrimRight(cfg.RelayURL, "/"),
		roomID:   room,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		streamHTTP: &http.Client{
			Timeout: 0, // SSE stream stays open indefinitely
		},
		logger: logger,
	}
}

func (t *RelayTransport) Name() string {
	return "relay (" + t.relayURL + ")"
}

// Start begins the background SSE subscription loop with automatic reconnection.
func (t *RelayTransport) Start(ctx context.Context) {
	go t.subscribeLoop(ctx)
}

// Publish encrypts and uploads a clipboard item to the relay server.
func (t *RelayTransport) Publish(ctx context.Context, item *protocol.ClipboardItem) error {
	pkt, err := protocol.EncodePacket(item, t.roomID, t.cipher)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/v1/relay/publish?room=%s", t.relayURL, url.QueryEscape(t.roomID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(pkt))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if t.cipher != nil {
		req.Header.Set("Authorization", "Bearer "+t.cipher.AuthToken())
	}
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("relay publish returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (t *RelayTransport) subscribeLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := t.consumeStream(ctx)
		if ctx.Err() != nil {
			return
		}
		t.logger.Printf("relay stream disconnected (%v); reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < 15*time.Second {
				backoff *= 2
			}
		}
	}
}

func (t *RelayTransport) consumeStream(ctx context.Context) error {
	endpoint := fmt.Sprintf("%s/v1/relay/stream?room=%s", t.relayURL, url.QueryEscape(t.roomID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Device-ID", t.cfg.DeviceID)
	if t.cipher != nil {
		req.Header.Set("Authorization", "Bearer "+t.cipher.AuthToken())
	}

	resp, err := t.streamHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	t.logger.Printf("connected to relay %s (room %.10s)", t.relayURL, t.roomID)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 128*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var notice protocol.RelayNotice
		if err := json.Unmarshal([]byte(payload), &notice); err != nil {
			continue
		}
		if notice.OriginID == t.cfg.DeviceID {
			continue
		}
		go t.applyNotice(ctx, notice)
	}
	return scanner.Err()
}

func (t *RelayTransport) applyNotice(ctx context.Context, notice protocol.RelayNotice) {
	var raw []byte
	var err error
	if notice.InlineB64 != "" {
		raw, err = base64.StdEncoding.DecodeString(notice.InlineB64)
	} else {
		raw, err = t.fetchLatest(ctx)
	}
	if err != nil || len(raw) == 0 {
		if err != nil {
			t.logger.Printf("relay fetch error: %v", err)
		}
		return
	}
	item, _, err := protocol.DecodePacket(raw, t.cipher, t.cfg.MaxPayloadBytes())
	if err != nil {
		t.logger.Printf("relay decode error: %v", err)
		return
	}
	_, _ = t.engine.HandleRemoteItem(ctx, item, false)
}

func (t *RelayTransport) fetchLatest(ctx context.Context) ([]byte, error) {
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	endpoint := fmt.Sprintf("%s/v1/relay/latest?room=%s", t.relayURL, url.QueryEscape(t.roomID))
	req, err := http.NewRequestWithContext(fctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if t.cipher != nil {
		req.Header.Set("Authorization", "Bearer "+t.cipher.AuthToken())
	}
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return protocol.ReadLimited(resp.Body, t.cfg.MaxPayloadBytes()+(1<<20))
}
