package sync

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

// mockBackend simulates a real OS clipboard (including firing a watch event on Write,
// exactly like Wayland wl-paste --watch and macOS NSPasteboard.changeCount!).
type mockBackend struct {
	name string

	mu      sync.Mutex
	current *protocol.ClipboardItem
	writes  []*protocol.ClipboardItem
	ch      chan clipboard.ChangeEvent
}

func newMockBackend(name string) *mockBackend {
	return &mockBackend{
		name: name,
		ch:   make(chan clipboard.ChangeEvent, 32),
	}
}

func (m *mockBackend) Name() string { return m.name }

func (m *mockBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current == nil {
		return nil, nil
	}
	cp := *m.current
	cp.Data = append([]byte(nil), m.current.Data...)
	return &cp, nil
}

func (m *mockBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	m.mu.Lock()
	cp := *item
	cp.Data = append([]byte(nil), item.Data...)
	m.current = &cp
	m.writes = append(m.writes, &cp)
	m.mu.Unlock()

	// Simulate real OS behavior: writing to the clipboard triggers the OS watcher!
	select {
	case m.ch <- clipboard.ChangeEvent{}:
	default:
	}
	return nil
}

func (m *mockBackend) Watch(ctx context.Context) (<-chan clipboard.ChangeEvent, error) {
	return m.ch, nil
}

func (m *mockBackend) Close() error { return nil }

// SimulateUserCopy models the user pressing Cmd+C / Ctrl+C (or iPhone Universal Clipboard arriving).
func (m *mockBackend) SimulateUserCopy(item *protocol.ClipboardItem) {
	m.mu.Lock()
	cp := *item
	cp.Data = append([]byte(nil), item.Data...)
	m.current = &cp
	m.mu.Unlock()
	m.ch <- clipboard.ChangeEvent{Item: &cp}
}

func (m *mockBackend) WriteCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.writes)
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func TestEndToEndMeshLinuxMacOSAndIOSContinuity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	secret, _ := protocol.GenerateSecret()
	cipher, _ := protocol.NewCipher(secret, "test-room")
	silentLog := log.New(io.Discard, "", 0)

	// Linux node
	linuxCfg := config.Default()
	linuxCfg.DeviceID = "linux-shadowcat"
	linuxCfg.DeviceName = "shadowcat"
	linuxCfg.Secret = secret
	linuxCfg.Room = "test-room"
	linuxClip := newMockBackend("mock-linux")
	linuxEngine := NewEngine(linuxCfg, linuxClip, silentLog)

	// macOS node (bridges Apple Universal Clipboard for iOS)
	macCfg := config.Default()
	macCfg.DeviceID = "macos-omen"
	macCfg.DeviceName = "omen"
	macCfg.Secret = secret
	macCfg.Room = "test-room"
	macClip := newMockBackend("mock-macos")
	macEngine := NewEngine(macCfg, macClip, silentLog)

	linuxMesh := NewMeshTransport(linuxCfg, linuxEngine, cipher, nil, silentLog)
	macMesh := NewMeshTransport(macCfg, macEngine, cipher, nil, silentLog)

	linuxSrv := httptest.NewServer(linuxMesh.routes())
	defer linuxSrv.Close()
	macSrv := httptest.NewServer(macMesh.routes())
	defer macSrv.Close()

	linuxCfg.StaticPeers = []string{strings.TrimPrefix(macSrv.URL, "http://")}
	macCfg.StaticPeers = []string{strings.TrimPrefix(linuxSrv.URL, "http://")}
	linuxMesh.refreshPeers(ctx)
	macMesh.refreshPeers(ctx)

	linuxEngine.AddTransport(linuxMesh)
	macEngine.AddTransport(macMesh)

	go func() { _ = linuxEngine.Run(ctx) }()
	go func() { _ = macEngine.Run(ctx) }()
	time.Sleep(40 * time.Millisecond)

	// 1. Copy text on Linux -> arrives on macOS (which broadcasts to iOS via Universal Clipboard)
	linuxClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindText,
		MIMEType: "text/plain;charset=utf-8",
		Data:     []byte("copied on linux!"),
	})
	waitForCondition(t, 2*time.Second, func() bool {
		item, _ := macClip.Read(ctx)
		return item != nil && string(item.Data) == "copied on linux!"
	}, "macOS receives Linux text")

	// Give echo loop time to fire if broken — Linux should NOT receive its own text back!
	time.Sleep(80 * time.Millisecond)
	if linuxClip.WriteCount() != 0 {
		t.Fatalf("echo loop detected: Linux got %d unexpected writes", linuxClip.WriteCount())
	}

	// 2. Copy PNG image on Linux -> arrives bit-for-bit on macOS
	pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x42}, 4096)...)
	linuxClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindImage,
		MIMEType: "image/png",
		Data:     pngBytes,
	})
	waitForCondition(t, 2*time.Second, func() bool {
		item, _ := macClip.Read(ctx)
		return item != nil && item.Kind == protocol.KindImage && bytes.Equal(item.Data, pngBytes)
	}, "macOS receives Linux PNG image")

	// 3. Copy on macOS locally ("old-mac-clip"), then iPhone copies ("from-iphone") via Continuity,
	//    then macOS automatically reverts back to "old-mac-clip" after 2 min -> Linux MUST keep "from-iphone"!
	macClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindText,
		MIMEType: "text/plain;charset=utf-8",
		Data:     []byte("old-mac-clip"),
	})
	waitForCondition(t, 2*time.Second, func() bool {
		item, _ := linuxClip.Read(ctx)
		return item != nil && string(item.Data) == "old-mac-clip"
	}, "Linux receives macOS text")

	macClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:          protocol.KindText,
		MIMEType:      "text/plain;charset=utf-8",
		ViaContinuity: true,
		Data:          []byte("from-iphone-continuity"),
	})
	waitForCondition(t, 2*time.Second, func() bool {
		item, _ := linuxClip.Read(ctx)
		return item != nil && string(item.Data) == "from-iphone-continuity"
	}, "Linux receives iPhone Universal Clipboard text via macOS")

	// Simulate Apple Universal Clipboard's 2-minute automatic revert back to "old-mac-clip"
	macClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:          protocol.KindText,
		MIMEType:      "text/plain;charset=utf-8",
		ViaContinuity: false,
		Data:          []byte("old-mac-clip"),
	})
	time.Sleep(120 * time.Millisecond)
	if cur, _ := linuxClip.Read(ctx); string(cur.Data) != "from-iphone-continuity" {
		t.Fatalf("Universal Clipboard revert overwrote Linux clipboard! got %q", string(cur.Data))
	}

	// 4. Direct iOS HTTP fallback push (/v1/ios/push) -> updates Linux AND rebroadcasts to macOS
	req, _ := http.NewRequest(http.MethodPost, linuxSrv.URL+"/v1/ios/push", strings.NewReader("direct-from-iphone-shortcut"))
	req.Header.Set("Authorization", "Bearer "+cipher.AuthToken())
	req.Header.Set("Content-Type", "text/plain;charset=utf-8")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("iOS push failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	waitForCondition(t, 2*time.Second, func() bool {
		l, _ := linuxClip.Read(ctx)
		m, _ := macClip.Read(ctx)
		return l != nil && m != nil && string(l.Data) == "direct-from-iphone-shortcut" && string(m.Data) == "direct-from-iphone-shortcut"
	}, "direct iOS push updates both Linux and macOS")

	// 5. Direct iOS HTTP fallback pull (/v1/ios/pull) & Keyboard JSON endpoint (/v1/ios/latest.json)
	pullReq, _ := http.NewRequest(http.MethodGet, linuxSrv.URL+"/v1/ios/pull", nil)
	pullReq.Header.Set("Authorization", "Bearer "+cipher.AuthToken())
	pullResp, err := http.DefaultClient.Do(pullReq)
	if err != nil || pullResp.StatusCode != http.StatusOK {
		t.Fatalf("iOS pull failed: err=%v status=%v", err, pullResp)
	}
	pulled, _ := io.ReadAll(pullResp.Body)
	pullResp.Body.Close()
	if string(pulled) != "direct-from-iphone-shortcut" {
		t.Fatalf("iOS pull returned %q", string(pulled))
	}

	jsonReq, _ := http.NewRequest(http.MethodGet, linuxSrv.URL+"/v1/ios/latest.json", nil)
	jsonReq.Header.Set("Authorization", "Bearer "+cipher.AuthToken())
	jsonResp, err := http.DefaultClient.Do(jsonReq)
	if err != nil || jsonResp.StatusCode != http.StatusOK {
		t.Fatalf("iOS latest.json failed: err=%v status=%v", err, jsonResp)
	}
	jsonBody, _ := io.ReadAll(jsonResp.Body)
	jsonResp.Body.Close()
	if !strings.Contains(string(jsonBody), `"has_text":true`) || !strings.Contains(string(jsonBody), "direct-from-iphone-shortcut") {
		t.Fatalf("unexpected latest.json body: %s", string(jsonBody))
	}

	// 6. Live SSE stream (/v1/ios/stream) used by UClipKeyboard receives Linux copies immediately
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	sReq, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, linuxSrv.URL+"/v1/ios/stream", nil)
	sReq.Header.Set("Authorization", "Bearer "+cipher.AuthToken())
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil || sResp.StatusCode != http.StatusOK {
		t.Fatalf("iOS stream failed: err=%v status=%v", err, sResp)
	}
	defer sResp.Body.Close()

	streamLine := make(chan string, 4)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := sResp.Body.Read(buf)
			if n > 0 {
				streamLine <- string(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	linuxClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindText,
		MIMEType: "text/plain;charset=utf-8",
		Data:     []byte("live-to-ios-keyboard"),
	})

	deadline := time.After(2 * time.Second)
	gotLive := false
	for !gotLive {
		select {
		case chunk := <-streamLine:
			if strings.Contains(chunk, "live-to-ios-keyboard") {
				gotLive = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE event on /v1/ios/stream")
		}
	}
}

func TestEndToEndE2EERelayInlineAndLargeMedia(t *testing.T) {
	silentLog := log.New(io.Discard, "", 0)
	relaySrv := NewRelayServer(protocol.DefaultMaxPayloadBytes, silentLog)
	httpRelay := httptest.NewServer(relaySrv.Handler())
	defer httpRelay.Close()
	defer relaySrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	secret, _ := protocol.GenerateSecret()
	cipher, _ := protocol.NewCipher(secret, "relay-room")

	linuxCfg := config.Default()
	linuxCfg.DeviceID = "linux-1"
	linuxCfg.DeviceName = "shadowcat"
	linuxCfg.Mode = "relay"
	linuxCfg.RelayURL = httpRelay.URL
	linuxCfg.Room = "relay-room"
	linuxCfg.Secret = secret

	macCfg := config.Default()
	macCfg.DeviceID = "mac-1"
	macCfg.DeviceName = "omen"
	macCfg.Mode = "relay"
	macCfg.RelayURL = httpRelay.URL
	macCfg.Room = "relay-room"
	macCfg.Secret = secret

	linuxClip := newMockBackend("linux")
	macClip := newMockBackend("mac")
	linuxEngine := NewEngine(linuxCfg, linuxClip, silentLog)
	macEngine := NewEngine(macCfg, macClip, silentLog)

	linuxRelay := NewRelayTransport(linuxCfg, linuxEngine, cipher, silentLog)
	macRelay := NewRelayTransport(macCfg, macEngine, cipher, silentLog)
	linuxEngine.AddTransport(linuxRelay)
	macEngine.AddTransport(macRelay)

	linuxRelay.Start(ctx)
	macRelay.Start(ctx)
	go func() { _ = linuxEngine.Run(ctx) }()
	go func() { _ = macEngine.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)

	// 1. Small text payload (inlined inside SSE notice for single-RTT delivery)
	linuxClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindText,
		MIMEType: "text/plain;charset=utf-8",
		Data:     []byte("e2ee relay text"),
	})
	waitForCondition(t, 2*time.Second, func() bool {
		item, _ := macClip.Read(ctx)
		return item != nil && string(item.Data) == "e2ee relay text"
	}, "mac receives small E2EE text via relay SSE")

	// 2. Large media payload (> 64 KiB threshold, triggers /v1/relay/latest fetch)
	largeMedia := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF, 0x01}, 40*1024) // 160 KiB
	macClip.SimulateUserCopy(&protocol.ClipboardItem{
		Kind:     protocol.KindFile,
		MIMEType: "video/mp4",
		Filename: "demo.mp4",
		Data:     largeMedia,
	})
	waitForCondition(t, 3*time.Second, func() bool {
		item, _ := linuxClip.Read(ctx)
		return item != nil && item.Kind == protocol.KindFile && item.Filename == "demo.mp4" && bytes.Equal(item.Data, largeMedia)
	}, "linux receives 160KiB E2EE video file via relay")
}

func TestLiveIPhoneStreamSkipsSnapshotAndAllowsRepeatedCopy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cfg := config.Default()
	logger := log.New(io.Discard, "", 0)
	engine := NewEngine(cfg, newMockBackend("linux"), logger)
	srv := httptest.NewServer(NewMeshTransport(cfg, engine, nil, nil, logger).routes())
	defer srv.Close()

	phone := func() {
		t.Helper()
		item := buildItemFromRawUpload([]byte("same text"), "text/plain", "", "iPhone")
		if ok, err := engine.HandleRemoteItem(ctx, item, false); !ok || err != nil {
			t.Fatalf("phone copy not applied: %v", err)
		}
	}
	phone()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/ios/stream?live=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	scan := bufio.NewScanner(resp.Body)
	if !scan.Scan() || scan.Text() != ": connected" {
		t.Fatalf("unexpected initial event %q (%v)", scan.Text(), scan.Err())
	}
	engine.handleLocalEvent(ctx, clipboard.ChangeEvent{Item: &protocol.ClipboardItem{
		Kind: protocol.KindText, Data: []byte("fresh linux copy"),
	}})
	phone()
	for _, want := range []string{"fresh linux copy", "same text"} {
		for scan.Scan() && !strings.HasPrefix(scan.Text(), "data: ") {
		}
		if !strings.Contains(scan.Text(), want) {
			t.Fatalf("want %q, got %q (%v)", want, scan.Text(), scan.Err())
		}
	}
}
