package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
	"github.com/narasaka/universal-clipboard/internal/tailscale"
)

const Version = "0.1.0"

// PeerStatus describes a known sync peer for `uclip status` / `uclip peers`.
type PeerStatus struct {
	HostName   string    `json:"host_name"`
	Address    string    `json:"address"`
	OS         string    `json:"os"`
	Source     string    `json:"source"` // "tailscale" or "static"
	Reachable  bool      `json:"reachable"`
	LastSeenAt time.Time `json:"last_seen_at,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
}

// MeshTransport handles direct peer-to-peer HTTP clipboard syncing over Tailscale (or static peers)
// and serves the local control API + direct iOS Shortcuts / Mobile Web fallback UI.
type MeshTransport struct {
	cfg        *config.Config
	engine     *Engine
	cipher     *protocol.Cipher
	discoverer *tailscale.Discoverer
	httpClient *http.Client
	logger     *log.Logger

	mu      sync.RWMutex
	peers   map[string]*peerState // keyed by addr host:port
	servers []*http.Server
}

type peerState struct {
	status      PeerStatus
	nextProbeAt time.Time
	failCount   int
}

// NewMeshTransport constructs a Tailscale P2P mesh transport & HTTP server.
func NewMeshTransport(cfg *config.Config, engine *Engine, cipher *protocol.Cipher, disc *tailscale.Discoverer, logger *log.Logger) *MeshTransport {
	if logger == nil {
		logger = log.Default()
	}
	return &MeshTransport{
		cfg:        cfg,
		engine:     engine,
		cipher:     cipher,
		discoverer: disc,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		logger: logger,
		peers:  make(map[string]*peerState),
	}
}

func (m *MeshTransport) Name() string {
	return "tailscale-mesh"
}

// Start binds HTTP listeners on Tailscale IP(s) and 127.0.0.1, then starts peer discovery.
func (m *MeshTransport) Start(ctx context.Context, listenOverride string) error {
	mux := m.routes()

	var addrs []string
	if listenOverride != "" {
		addrs = append(addrs, listenOverride)
	} else {
		// Always bind localhost for local CLI (`uclip status`, `uclip peers`).
		addrs = append(addrs, fmt.Sprintf("127.0.0.1:%d", m.cfg.Port))
		if m.discoverer != nil && m.discoverer.Available() {
			if snap, err := m.discoverer.Refresh(ctx); err == nil {
				for _, ip := range snap.Self.TailscaleIPs {
					addrs = append(addrs, net.JoinHostPort(ip, strconv.Itoa(m.cfg.Port)))
				}
			} else {
				m.logger.Printf("tailscale status unavailable (%v); binding 0.0.0.0:%d", err, m.cfg.Port)
				addrs = []string{fmt.Sprintf(":%d", m.cfg.Port)}
			}
		} else {
			addrs = []string{fmt.Sprintf(":%d", m.cfg.Port)}
		}
	}

	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			// If IPv6 Tailscale bind fails on a host without IPv6, keep going if IPv4 succeeded.
			if len(m.servers) > 0 {
				m.logger.Printf("optional listen on %s skipped: %v", addr, err)
				continue
			}
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		srv := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		m.servers = append(m.servers, srv)
		m.logger.Printf("listening on http://%s", ln.Addr().String())
		go func(s *http.Server, l net.Listener) {
			if err := s.Serve(l); err != nil && err != http.ErrServerClosed {
				m.logger.Printf("http server %s stopped: %v", l.Addr().String(), err)
			}
		}(srv, ln)
	}

	go m.discoveryLoop(ctx)
	return nil
}

// Close shuts down all HTTP listeners gracefully.
func (m *MeshTransport) Close(ctx context.Context) error {
	for _, s := range m.servers {
		_ = s.Shutdown(ctx)
	}
	return nil
}

// PeerStatuses returns the current discovered peers and their health.
func (m *MeshTransport) PeerStatuses() []PeerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PeerStatus, 0, len(m.peers))
	for _, p := range m.peers {
		out = append(out, p.status)
	}
	return out
}

// Publish pushes a clipboard item to every known peer concurrently.
func (m *MeshTransport) Publish(ctx context.Context, item *protocol.ClipboardItem) error {
	room := m.cfg.Room
	if m.cipher != nil {
		room = m.cipher.RoomID()
	}
	pkt, err := protocol.EncodePacket(item, room, m.cipher)
	if err != nil {
		return err
	}

	targets := m.activeTargets()
	if len(targets) == 0 {
		// Trigger a quick discovery refresh in case a peer just came online.
		m.refreshPeers(ctx)
		targets = m.activeTargets()
	}

	var wg sync.WaitGroup
	for _, addr := range targets {
		wg.Add(1)
		go func(peerAddr string) {
			defer wg.Done()
			if err := m.pushToPeer(ctx, peerAddr, pkt); err != nil {
				m.markPeerFailure(peerAddr, err)
			} else {
				m.markPeerSuccess(peerAddr, "")
			}
		}(addr)
	}
	wg.Wait()
	return nil
}

func (m *MeshTransport) activeTargets() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	var targets []string
	for addr, ps := range m.peers {
		if ps.status.Reachable || now.After(ps.nextProbeAt) {
			targets = append(targets, addr)
		}
	}
	return targets
}

func (m *MeshTransport) pushToPeer(ctx context.Context, addr string, pkt []byte) error {
	url := fmt.Sprintf("http://%s/v1/clipboard", addr)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(pkt))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Uclip-Device", m.cfg.DeviceID)
	if m.cipher != nil {
		req.Header.Set("Authorization", "Bearer "+m.cipher.AuthToken())
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("peer %s returned HTTP %d", addr, resp.StatusCode)
	}
	return nil
}

func (m *MeshTransport) discoveryLoop(ctx context.Context) {
	m.refreshPeers(ctx)
	m.probePeers(ctx, m.cfg.PullOnStart)

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refreshPeers(ctx)
			m.probePeers(ctx, false)
		}
	}
}

func (m *MeshTransport) refreshPeers(ctx context.Context) {
	seen := make(map[string]bool)

	// 1. Static peers from config
	for _, raw := range m.cfg.StaticPeers {
		addr := raw
		if !strings.Contains(addr, ":") {
			addr = net.JoinHostPort(addr, strconv.Itoa(m.cfg.Port))
		}
		seen[addr] = true
		m.mu.Lock()
		if _, exists := m.peers[addr]; !exists {
			m.peers[addr] = &peerState{
				status: PeerStatus{
					HostName: raw,
					Address:  addr,
					Source:   "static",
				},
			}
		}
		m.mu.Unlock()
	}

	// 2. Auto-discovered Tailscale peers
	if m.discoverer != nil && m.discoverer.Available() {
		if _, err := m.discoverer.Refresh(ctx); err == nil {
			for _, p := range m.discoverer.SameUserSyncPeers(m.cfg.ExcludePeers) {
				ip := p.PrimaryIP()
				if ip == "" {
					continue
				}
				addr := net.JoinHostPort(ip, strconv.Itoa(m.cfg.Port))
				seen[addr] = true
				m.mu.Lock()
				if existing, ok := m.peers[addr]; ok {
					existing.status.HostName = p.HostName
					existing.status.OS = p.OS
				} else {
					m.peers[addr] = &peerState{
						status: PeerStatus{
							HostName: p.HostName,
							Address:  addr,
							OS:       p.OS,
							Source:   "tailscale",
						},
					}
				}
				m.mu.Unlock()
			}
		}
	}

	// Remove peers that went offline in Tailscale
	m.mu.Lock()
	for addr, ps := range m.peers {
		if ps.status.Source == "tailscale" && !seen[addr] {
			delete(m.peers, addr)
		}
	}
	m.mu.Unlock()
}

func (m *MeshTransport) probePeers(ctx context.Context, pullLatest bool) {
	m.mu.RLock()
	now := time.Now()
	var toProbe []string
	for addr, ps := range m.peers {
		if ps.status.Reachable || now.After(ps.nextProbeAt) {
			toProbe = append(toProbe, addr)
		}
	}
	m.mu.RUnlock()

	for _, addr := range toProbe {
		go func(peerAddr string) {
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(pctx, http.MethodGet, fmt.Sprintf("http://%s/v1/health", peerAddr), nil)
			if err != nil {
				return
			}
			if m.cipher != nil {
				req.Header.Set("Authorization", "Bearer "+m.cipher.AuthToken())
			}
			resp, err := m.httpClient.Do(req)
			if err != nil {
				m.markPeerFailure(peerAddr, err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				m.markPeerFailure(peerAddr, fmt.Errorf("HTTP %d", resp.StatusCode))
				return
			}
			var health protocol.PeerHealth
			if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
				m.markPeerFailure(peerAddr, err)
				return
			}
			if health.DeviceID == m.cfg.DeviceID {
				// Ignore self
				m.mu.Lock()
				delete(m.peers, peerAddr)
				m.mu.Unlock()
				return
			}
			m.markPeerSuccess(peerAddr, health.OS)
			if pullLatest && health.LatestHash != "" {
				latest := m.engine.Latest()
				if latest == nil || (health.LatestTS > latest.Timestamp && health.LatestHash != latest.Hash) {
					m.pullLatestFromPeer(ctx, peerAddr)
				}
			}
		}(addr)
	}
}

func (m *MeshTransport) pullLatestFromPeer(ctx context.Context, addr string) {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, fmt.Sprintf("http://%s/v1/clipboard/latest", addr), nil)
	if err != nil {
		return
	}
	if m.cipher != nil {
		req.Header.Set("Authorization", "Bearer "+m.cipher.AuthToken())
	}
	resp, err := m.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	defer resp.Body.Close()
	raw, err := protocol.ReadLimited(resp.Body, m.cfg.MaxPayloadBytes()+(1<<20))
	if err != nil {
		return
	}
	item, _, err := protocol.DecodePacket(raw, m.cipher, m.cfg.MaxPayloadBytes())
	if err != nil {
		return
	}
	_, _ = m.engine.HandleRemoteItem(ctx, item, false)
}

func (m *MeshTransport) markPeerSuccess(addr, osName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ps, ok := m.peers[addr]; ok {
		if !ps.status.Reachable {
			m.logger.Printf("peer online: %s (%s)", ps.status.HostName, addr)
		}
		ps.status.Reachable = true
		ps.status.LastSeenAt = time.Now()
		ps.status.LastError = ""
		if osName != "" {
			ps.status.OS = osName
		}
		ps.failCount = 0
		ps.nextProbeAt = time.Time{}
	}
}

func (m *MeshTransport) markPeerFailure(addr string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ps, ok := m.peers[addr]; ok {
		ps.status.Reachable = false
		ps.status.LastError = err.Error()
		ps.failCount++
		backoff := time.Duration(ps.failCount) * 15 * time.Second
		if backoff > 2*time.Minute {
			backoff = 2 * time.Minute
		}
		ps.nextProbeAt = time.Now().Add(backoff)
	}
}

func (m *MeshTransport) authorize(r *http.Request) bool {
	// 1. If a shared secret is configured, verify bearer token (or allow loopback for local CLI).
	if m.cipher != nil {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
				return true
			}
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		return m.cipher.VerifyToken(token)
	}

	// 2. Without a shared secret, require same Tailscale UserID (or loopback).
	if m.discoverer != nil && m.discoverer.Available() {
		_, ok := m.discoverer.IsSameUserIP(r.Context(), r.RemoteAddr)
		return ok
	}

	// 3. Fallback when running without Tailscale and without secret: loopback only.
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return false
}

func (m *MeshTransport) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", m.handleHealth)
	mux.HandleFunc("/v1/status", m.handleStatus)
	mux.HandleFunc("/v1/clipboard", m.handleClipboardPush)
	mux.HandleFunc("/v1/clipboard/latest", m.handleClipboardLatest)

	// Direct iOS endpoints for the Linux iPhone helper and optional manual clients.
	mux.HandleFunc("/v1/ios/clipboard", m.handleIOSClipboard)
	mux.HandleFunc("/v1/ios/pull", m.handleIOSPull)
	mux.HandleFunc("/v1/ios/push", m.handleIOSPush)
	mux.HandleFunc("/v1/ios/latest.json", m.handleIOSLatestJSON)
	mux.HandleFunc("/v1/ios/stream", m.handleIOSStream)
	mux.HandleFunc("/", m.handleMobileUI)
	return mux
}

func (m *MeshTransport) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	h := protocol.PeerHealth{
		DeviceID:   m.cfg.DeviceID,
		DeviceName: m.cfg.DeviceName,
		OS:         runtime.GOOS,
		Version:    Version,
	}
	if latest := m.engine.Latest(); latest != nil {
		h.LatestID = latest.ID
		h.LatestHash = latest.Hash
		h.LatestTS = latest.Timestamp
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (m *MeshTransport) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var tsInfo any
	if m.discoverer != nil {
		if snap := m.discoverer.Snapshot(); snap != nil {
			tsInfo = map[string]any{
				"self":  snap.Self,
				"peers": snap.Peers,
			}
		}
	}
	resp := map[string]any{
		"version":    Version,
		"device_id":  m.cfg.DeviceID,
		"device":     m.cfg.DeviceName,
		"os":         runtime.GOOS,
		"mode":       m.cfg.Mode,
		"port":       m.cfg.Port,
		"backend":    m.engine.BackendName(),
		"encrypted":  m.cipher != nil,
		"stats":      m.engine.Stats(),
		"sync_peers": m.PeerStatuses(),
		"tailscale":  tsInfo,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *MeshTransport) handleClipboardPush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	raw, err := protocol.ReadLimited(r.Body, m.cfg.MaxPayloadBytes()+(1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	item, _, err := protocol.DecodePacket(raw, m.cipher, m.cfg.MaxPayloadBytes())
	if err != nil {
		http.Error(w, "invalid packet: "+err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := m.engine.HandleRemoteItem(r.Context(), item, false); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *MeshTransport) handleClipboardLatest(w http.ResponseWriter, r *http.Request) {
	if !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	latest := m.engine.Latest()
	if latest == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	room := m.cfg.Room
	if m.cipher != nil {
		room = m.cipher.RoomID()
	}
	pkt, err := protocol.EncodePacket(latest, room, m.cipher)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(pkt)
}

// handleIOSClipboard supports GET (pull raw text/image/file) and POST (push raw text/image/file)
// directly from iOS Shortcuts, the iOS SwiftUI companion app, or mobile Safari over Tailscale.
func (m *MeshTransport) handleIOSClipboard(w http.ResponseWriter, r *http.Request) {
	if !m.cfg.ShortcutsEnabled {
		http.Error(w, "iOS direct endpoint disabled", http.StatusNotFound)
		return
	}
	if !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		m.handleIOSPull(w, r)
	case http.MethodPost, http.MethodPut:
		m.handleIOSPush(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (m *MeshTransport) handleIOSPull(w http.ResponseWriter, r *http.Request) {
	if !m.cfg.ShortcutsEnabled || !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Read fresh local clipboard first so iOS always gets the latest Linux/Mac copy.
	if fresh, err := m.engine.backend.Read(r.Context()); err == nil && fresh != nil && len(fresh.Data) > 0 {
		fresh.Finalize(m.cfg.DeviceID, runtime.GOOS, m.cfg.DeviceName)
		w.Header().Set("Content-Type", fresh.MIMEType)
		w.Header().Set("X-Uclip-Kind", string(fresh.Kind))
		w.Header().Set("X-Uclip-Hash", fresh.Hash)
		w.Header().Set("X-Uclip-Origin", fresh.OriginName)
		if fresh.Filename != "" {
			w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", fresh.Filename))
		}
		_, _ = w.Write(fresh.Data)
		return
	}
	latest := m.engine.Latest()
	if latest == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", latest.MIMEType)
	w.Header().Set("X-Uclip-Kind", string(latest.Kind))
	w.Header().Set("X-Uclip-Hash", latest.Hash)
	w.Header().Set("X-Uclip-Origin", latest.OriginName)
	if latest.Filename != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", latest.Filename))
	}
	_, _ = w.Write(latest.Data)
}

// handleIOSLatestJSON returns lightweight JSON metadata + text for the iOS Custom Keyboard Extension.
func (m *MeshTransport) handleIOSLatestJSON(w http.ResponseWriter, r *http.Request) {
	if !m.cfg.ShortcutsEnabled || !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var item *protocol.ClipboardItem
	if fresh, err := m.engine.backend.Read(r.Context()); err == nil && fresh != nil && len(fresh.Data) > 0 {
		fresh.Finalize(m.cfg.DeviceID, runtime.GOOS, m.cfg.DeviceName)
		item = fresh
	} else {
		item = m.engine.Latest()
	}

	w.Header().Set("Content-Type", "application/json")
	if item == nil || item.Kind != protocol.KindText || len(item.Data) == 0 {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"has_text": false,
			"device":   m.cfg.DeviceName,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"has_text":  true,
		"text":      string(item.Data),
		"hash":      item.Hash,
		"origin":    item.OriginName,
		"device":    m.cfg.DeviceName,
		"timestamp": item.Timestamp,
	})
}

// handleIOSStream pushes text changes to the iPhone helper and legacy clients over SSE.
func (m *MeshTransport) handleIOSStream(w http.ResponseWriter, r *http.Request) {
	if !m.cfg.ShortcutsEnabled || !m.authorize(r) {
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

	ch, unsub := m.engine.Subscribe()
	defer unsub()

	sendItem := func(item *protocol.ClipboardItem) {
		if item == nil || item.Kind != protocol.KindText || len(item.Data) == 0 {
			return
		}
		payload, err := json.Marshal(map[string]any{
			"has_text":  true,
			"text":      string(item.Data),
			"hash":      item.Hash,
			"origin":    item.OriginName,
			"device":    m.cfg.DeviceName,
			"timestamp": item.Timestamp,
		})
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: clip\ndata: %s\n\n", payload)
		flusher.Flush()
	}

	// A paired iPhone already has its own clipboard. Only send new changes
	// to it, including after a Wi-Fi reconnect. Keyboards still get a snapshot.
	var initial *protocol.ClipboardItem
	if r.URL.Query().Get("live") != "1" {
		initial = m.engine.Latest()
	}
	if initial != nil && initial.Kind == protocol.KindText && len(initial.Data) > 0 {
		sendItem(initial)
	} else {
		_, _ = fmt.Fprintf(w, ": connected\n\n")
		flusher.Flush()
	}

	hb := time.NewTicker(25 * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-hb.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case item := <-ch:
			sendItem(item)
		}
	}
}

func (m *MeshTransport) handleIOSPush(w http.ResponseWriter, r *http.Request) {
	if !m.cfg.ShortcutsEnabled || !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var data []byte
	var contentType string
	var filename string

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(int64(m.cfg.MaxPayloadBytes())); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		file, hdr, err := r.FormFile("file")
		if err == nil {
			defer file.Close()
			data, err = protocol.ReadLimited(file, m.cfg.MaxPayloadBytes())
			if err != nil {
				http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			filename = hdr.Filename
			contentType = hdr.Header.Get("Content-Type")
		} else if txt := r.FormValue("text"); txt != "" {
			data = []byte(txt)
			contentType = "text/plain;charset=utf-8"
		}
	} else {
		var err error
		data, err = protocol.ReadLimited(r.Body, m.cfg.MaxPayloadBytes())
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		contentType = r.Header.Get("Content-Type")
		filename = r.Header.Get("X-Uclip-Filename")
	}

	if len(data) == 0 {
		http.Error(w, "empty payload", http.StatusBadRequest)
		return
	}

	item := buildItemFromRawUpload(data, contentType, filename, r.Header.Get("X-Uclip-Origin"))
	applied, err := m.engine.HandleRemoteItem(r.Context(), item, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"applied": applied,
		"kind":    item.Kind,
		"mime":    item.MIMEType,
		"bytes":   len(item.Data),
		"hash":    item.Hash,
	})
}

func buildItemFromRawUpload(data []byte, contentType, filename, originName string) *protocol.ClipboardItem {
	if originName == "" {
		originName = "iOS"
	}
	mime := protocol.NormalizeMIME(contentType)
	var kind protocol.Kind

	if imgMIME := clipboard.GuessImageMIME(filename, data); imgMIME != "" && (mime == "" || mime == "application/octet-stream" || strings.HasPrefix(mime, "image/")) {
		kind = protocol.KindImage
		mime = imgMIME
	} else if strings.HasPrefix(mime, "image/") {
		kind = protocol.KindImage
	} else if strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/") || (filename != "" && !strings.HasPrefix(mime, "text/")) {
		kind = protocol.KindFile
		if filename == "" {
			filename = "ios-media" + extForMIME(mime)
		}
		if mime == "" || mime == "application/octet-stream" {
			mime = clipboard.GuessFileMIME(filename, data)
		}
	} else {
		kind = protocol.KindText
		mime = "text/plain;charset=utf-8"
	}

	item := &protocol.ClipboardItem{
		OriginID:   "ios-direct-" + originName,
		OriginOS:   "ios",
		OriginName: originName,
		Kind:       kind,
		MIMEType:   mime,
		Filename:   filepath.Base(filename),
		Data:       data,
	}
	if kind != protocol.KindFile {
		item.Filename = ""
	}
	item.Finalize(item.OriginID, "ios", originName)
	return item
}

func extForMIME(mime string) string {
	switch mime {
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	case "application/pdf":
		return ".pdf"
	default:
		return ".bin"
	}
}

func (m *MeshTransport) handleMobileUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if !m.cfg.ShortcutsEnabled || !m.authorize(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, mobileUIHTML)
}

const mobileUIHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta name="apple-mobile-web-app-capable" content="yes">
<title>uclip — Universal Clipboard</title>
<style>
  :root { color-scheme: dark; font-family: -apple-system, BlinkMacSystemFont, system-ui, sans-serif; }
  body { margin: 0; padding: 20px; background: #0c0d10; color: #f3f4f6; max-width: 560px; margin-inline: auto; }
  h1 { font-size: 20px; margin: 0 0 6px; }
  .sub { color: #9ca3af; font-size: 13px; margin: 0 0 18px; }
  .card { background: #16181e; border: 1px solid #262934; border-radius: 14px; padding: 16px; margin-bottom: 14px; }
  button { width: 100%; padding: 14px; border-radius: 12px; border: 0; font-size: 16px; font-weight: 600; cursor: pointer; margin-bottom: 10px; }
  .primary { background: #3b82f6; color: #fff; }
  .secondary { background: #262934; color: #f3f4f6; }
  textarea { width: 100%; min-height: 92px; box-sizing: border-box; background: #0c0d10; color: #f3f4f6; border: 1px solid #2d3140; border-radius: 10px; padding: 10px; font-size: 15px; margin-bottom: 10px; }
  img { max-width: 100%; border-radius: 10px; margin-top: 8px; display: none; }
  #status { font-size: 13px; color: #93c5fd; min-height: 18px; }
  input[type=file] { width: 100%; margin: 8px 0 10px; color: #9ca3af; }
</style>
</head>
<body>
  <h1>Universal Clipboard</h1>
  <p class="sub">Direct iOS fallback when away from your Mac. When your Mac is awake nearby, Apple Universal Clipboard syncs automatically with zero extra steps.</p>

  <div class="card">
    <button class="primary" onclick="pullToPhone()">Pull Latest Text from Linux / Mac</button>
    <div id="status"></div>
  </div>

  <div class="card">
    <textarea id="txt" placeholder="Paste text here to send to Linux / Mac..."></textarea>
    <button class="secondary" onclick="pushText()">Send Text to Linux / Mac</button>
  </div>

<script>
const statusEl = document.getElementById('status');
const txtEl = document.getElementById('txt');
const token = new URLSearchParams(location.search).get('token');
function authHeaders(extra) {
  const h = Object.assign({}, extra || {});
  if (token) h['Authorization'] = 'Bearer ' + token;
  return h;
}
async function pullToPhone() {
  statusEl.textContent = 'Pulling...';
  try {
    const res = await fetch('/v1/ios/latest.json', { headers: authHeaders() });
    if (!res.ok) { statusEl.textContent = 'Error: HTTP ' + res.status; return; }
    const data = await res.json();
    if (!data.has_text) { statusEl.textContent = 'Clipboard is empty.'; return; }
    txtEl.value = data.text;
    try {
      await navigator.clipboard.writeText(data.text);
      statusEl.textContent = 'Copied text from ' + data.origin + ' (' + data.text.length + ' chars).';
    } catch (_) {
      statusEl.textContent = 'Fetched text from ' + data.origin + ' into box below.';
    }
  } catch (e) { statusEl.textContent = 'Error: ' + e; }
}
async function pushText() {
  const t = txtEl.value;
  if (!t) return;
  statusEl.textContent = 'Sending text...';
  const res = await fetch('/v1/ios/push', {
    method: 'POST',
    headers: authHeaders({ 'Content-Type': 'text/plain;charset=utf-8', 'X-Uclip-Origin': 'iPhone' }),
    body: t
  });
  statusEl.textContent = res.ok ? 'Sent to Linux / Mac!' : ('Failed: ' + res.status);
}
</script>
</body>
</html>
`
