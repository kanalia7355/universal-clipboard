package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
	usync "github.com/narasaka/universal-clipboard/internal/sync"
	"github.com/narasaka/universal-clipboard/internal/tailscale"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "up", "daemon", "run":
		err = runDaemon(args)
	case "relay":
		err = runRelay(args)
	case "status":
		err = runStatus(args)
	case "peers":
		err = runPeers(args)
	case "copy":
		err = runCopy(args)
	case "paste":
		err = runPaste(args)
	case "keygen":
		err = runKeygen()
	case "doctor":
		err = runDoctor()
	case "version", "-v", "--version":
		fmt.Printf("uclip %s (%s/%s)\n", usync.Version, runtime.GOOS, runtime.GOARCH)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`uclip — Seamless Universal Clipboard across Linux, macOS, and iOS

Usage:
  uclip up [flags]      Start the clipboard sync daemon (Tailscale mesh / relay)
  uclip relay [flags]   Run a standalone zero-knowledge E2EE relay server
  uclip status          Show daemon health, peers, and sync stats
  uclip peers           List discovered Tailscale peers
  uclip copy [text]     Copy text/stdin to local clipboard (and sync)
  uclip paste           Output current local clipboard to stdout
  uclip keygen          Generate a random 256-bit E2EE secret
  uclip doctor          Check clipboard backend, Tailscale, and Continuity readiness
  uclip version         Print version information
`)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath(), "path to config.json")
	port := fs.Int("port", 0, "HTTP listen port (default 8377)")
	mode := fs.String("mode", "", "sync mode: tailscale, relay, or hybrid")
	relayURL := fs.String("relay", "", "relay server base URL (e.g. http://reyna:8377)")
	secret := fs.String("secret", "", "shared E2EE secret (required for untrusted relays, optional on Tailscale)")
	room := fs.String("room", "", "room name (default: default)")
	peersFlag := fs.String("peers", "", "comma-separated static peer addresses (host:port)")
	listen := fs.String("listen", "", "override listen address (e.g. 0.0.0.0:8377)")
	pullOnStart := fs.Bool("pull-on-start", false, "pull latest clipboard from online peers on startup")
	enableImages := fs.Bool("images", false, "enable image syncing (experimental; text-only by default)")
	enableFiles := fs.Bool("files", false, "enable media/file syncing (experimental; text-only by default)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if *port > 0 {
		cfg.Port = *port
	}
	if *mode != "" {
		cfg.Mode = *mode
	}
	if *relayURL != "" {
		cfg.RelayURL = *relayURL
		if *mode == "" && cfg.Mode == "tailscale" {
			cfg.Mode = "hybrid"
		}
	}
	if *secret != "" {
		cfg.Secret = *secret
	} else if envSecret := os.Getenv("UCLIP_SECRET"); envSecret != "" {
		cfg.Secret = envSecret
	}
	if *room != "" {
		cfg.Room = *room
	}
	if *peersFlag != "" {
		for _, p := range strings.Split(*peersFlag, ",") {
			if p = strings.TrimSpace(p); p != "" {
				cfg.StaticPeers = append(cfg.StaticPeers, p)
			}
		}
	}
	if *pullOnStart {
		cfg.PullOnStart = true
	}
	if *enableImages {
		cfg.SyncImages = true
	}
	if *enableFiles {
		cfg.SyncFiles = true
	}

	cipher, err := protocol.NewCipher(cfg.Secret, cfg.Room)
	if err != nil {
		return fmt.Errorf("init crypto: %w", err)
	}

	backend, err := clipboard.New(clipboard.Options{
		MaxBytes:        cfg.MaxPayloadBytes(),
		SyncImages:      cfg.SyncImages,
		SyncFiles:       cfg.SyncFiles,
		SyncRemoteApple: cfg.SyncRemoteApple,
		PollInterval:    time.Duration(cfg.PollIntervalMs) * time.Millisecond,
		CacheDir:        config.CacheDir(),
	})
	if err != nil {
		return fmt.Errorf("init clipboard backend: %w", err)
	}
	defer backend.Close()

	logger := log.New(os.Stdout, "[uclip] ", log.LstdFlags)
	engine := usync.NewEngine(cfg, backend, logger)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	disc := tailscale.NewDiscoverer()
	mesh := usync.NewMeshTransport(cfg, engine, cipher, disc, logger)

	useMesh := cfg.Mode == "tailscale" || cfg.Mode == "hybrid" || cfg.Mode == ""
	useRelay := (cfg.Mode == "relay" || cfg.Mode == "hybrid") && cfg.RelayURL != ""

	if useMesh {
		engine.AddTransport(mesh)
	}
	if err := mesh.Start(ctx, *listen); err != nil {
		return fmt.Errorf("start mesh server: %w", err)
	}
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		_ = mesh.Close(sctx)
	}()

	if useRelay {
		rt := usync.NewRelayTransport(cfg, engine, cipher, logger)
		engine.AddTransport(rt)
		rt.Start(ctx)
	}

	logger.Printf("uclip %s started on %s (%s) mode=%s encrypted=%v",
		usync.Version, cfg.DeviceName, runtime.GOOS, cfg.Mode, cipher != nil)

	if err := engine.Run(ctx); err != nil && err != context.Canceled {
		return err
	}
	logger.Printf("shutting down cleanly")
	return nil
}

func runRelay(args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	listen := fs.String("listen", fmt.Sprintf(":%d", config.DefaultPort), "address to listen on")
	maxMB := fs.Int("max-mb", 50, "maximum payload size in MiB")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := log.New(os.Stdout, "[uclip-relay] ", log.LstdFlags)
	srv := usync.NewRelayServer(*maxMB<<20, logger)

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go func() {
		<-ctx.Done()
		srv.Close()
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		_ = httpSrv.Shutdown(sctx)
	}()

	logger.Printf("E2EE relay server listening on %s (in-memory only, max %d MiB)", *listen, *maxMB)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	port := fs.Int("port", config.DefaultPort, "local daemon port")
	asJSON := fs.Bool("json", false, "output raw JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/status", *port))
	if err != nil {
		return fmt.Errorf("daemon not reachable on 127.0.0.1:%d (%w) — run `uclip up` first", *port, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(body))
		return nil
	}

	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return err
	}

	fmt.Printf("uclip %v — %v (%v)\n", data["version"], data["device"], data["os"])
	fmt.Printf("  Backend:   %v\n", data["backend"])
	fmt.Printf("  Mode:      %v (E2EE: %v)\n", data["mode"], data["encrypted"])

	if stats, ok := data["stats"].(map[string]any); ok {
		fmt.Printf("  Synced:    sent=%v received=%v via_ios_continuity=%v echoes_suppressed=%v\n",
			stats["sent_count"], stats["received_count"], stats["continuity_count"], stats["suppressed_echoes"])
		if lo, ok := stats["last_origin"]; ok && lo != "" {
			fmt.Printf("  Last item: %v (%v bytes) from %v\n", stats["last_kind"], stats["last_bytes"], lo)
		}
	}

	if peers, ok := data["sync_peers"].([]any); ok {
		fmt.Printf("  Sync peers (%d):\n", len(peers))
		for _, raw := range peers {
			if p, ok := raw.(map[string]any); ok {
				state := "waiting"
				if r, _ := p["reachable"].(bool); r {
					state = "CONNECTED"
				}
				fmt.Printf("    - %-16v %-22v [%-7v] %s\n", p["host_name"], p["address"], p["os"], state)
			}
		}
	}

	if ts, ok := data["tailscale"].(map[string]any); ok {
		if self, ok := ts["self"].(map[string]any); ok {
			if ips, ok := self["tailscale_ips"].([]any); ok && len(ips) > 0 {
				fmt.Printf("  iOS fallback UI / Shortcuts URL: http://%v:%v/\n", ips[0], data["port"])
			}
		}
	}
	return nil
}

func runPeers(args []string) error {
	disc := tailscale.NewDiscoverer()
	if !disc.Available() {
		return fmt.Errorf("tailscale CLI not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snap, err := disc.Refresh(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Self: %s (%s) IP=%s\n\n", snap.Self.HostName, snap.Self.OS, snap.Self.PrimaryIP())
	for _, p := range snap.Peers {
		state := "offline"
		if p.Online {
			state = "online"
		}
		note := ""
		if strings.EqualFold(p.OS, "ios") {
			note = " (syncs via macOS Universal Clipboard or direct iOS API)"
		} else if strings.EqualFold(p.OS, "macos") {
			note = " (bridges iOS Universal Clipboard <-> Linux)"
		}
		fmt.Printf("  %-18s %-16s %-8s %-7s%s\n", p.HostName, p.PrimaryIP(), p.OS, state, note)
	}
	return nil
}

func runCopy(args []string) error {
	var data []byte
	var err error
	if len(args) > 0 && args[0] != "-" {
		data = []byte(strings.Join(args, " "))
	} else {
		data, err = io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
	}
	cfg, _ := config.Load(config.DefaultPath())
	backend, err := clipboard.New(clipboard.Options{
		MaxBytes:   cfg.MaxPayloadBytes(),
		SyncImages: true,
		SyncFiles:  true,
		CacheDir:   config.CacheDir(),
	})
	if err != nil {
		return err
	}
	defer backend.Close()
	item := &protocol.ClipboardItem{
		Kind:     protocol.KindText,
		MIMEType: "text/plain;charset=utf-8",
		Data:     data,
	}
	return backend.Write(context.Background(), item)
}

func runPaste(args []string) error {
	cfg, _ := config.Load(config.DefaultPath())
	backend, err := clipboard.New(clipboard.Options{
		MaxBytes:        cfg.MaxPayloadBytes(),
		SyncImages:      true,
		SyncFiles:       true,
		SyncRemoteApple: true,
		CacheDir:        config.CacheDir(),
	})
	if err != nil {
		return err
	}
	defer backend.Close()
	item, err := backend.Read(context.Background())
	if err != nil {
		return err
	}
	if item == nil {
		return nil
	}
	_, err = os.Stdout.Write(item.Data)
	return err
}

func runKeygen() error {
	sec, err := protocol.GenerateSecret()
	if err != nil {
		return err
	}
	fmt.Println(sec)
	return nil
}

func runDoctor() error {
	fmt.Printf("uclip doctor (%s/%s)\n\n", runtime.GOOS, runtime.GOARCH)

	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		fmt.Printf("[FAIL] Config (%s): %v\n", config.DefaultPath(), err)
	} else {
		fmt.Printf("[OK]   Config: %s (mode=%s, port=%d)\n", config.DefaultPath(), cfg.Mode, cfg.Port)
	}

	backend, err := clipboard.New(clipboard.Options{
		MaxBytes:        protocol.DefaultMaxPayloadBytes,
		SyncImages:      true,
		SyncFiles:       true,
		SyncRemoteApple: true,
		CacheDir:        config.CacheDir(),
	})
	if err != nil {
		fmt.Printf("[FAIL] Clipboard backend: %v\n", err)
	} else {
		fmt.Printf("[OK]   Clipboard backend: %s\n", backend.Name())
		_ = backend.Close()
	}

	disc := tailscale.NewDiscoverer()
	if !disc.Available() {
		fmt.Printf("[WARN] Tailscale CLI not found (install Tailscale or use --relay mode)\n")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		snap, err := disc.Refresh(ctx)
		if err != nil {
			fmt.Printf("[WARN] Tailscale status error: %v\n", err)
		} else {
			fmt.Printf("[OK]   Tailscale connected: %s (%s)\n", snap.Self.HostName, snap.Self.PrimaryIP())
			var macs, iosCount, linuxCount int
			for _, p := range snap.Peers {
				if !p.Online {
					continue
				}
				switch strings.ToLower(p.OS) {
				case "macos":
					macs++
				case "ios":
					iosCount++
				case "linux":
					linuxCount++
				}
			}
			fmt.Printf("       Online tailnet peers: %d macOS, %d iOS, %d Linux\n", macs, iosCount, linuxCount)
			if macs == 0 && iosCount > 0 {
				fmt.Printf("[INFO] No macOS peer currently online. When a Mac is awake nearby, iOS syncs with zero extra steps via Apple Universal Clipboard. Otherwise use http://%s:%d/ on iOS.\n",
					snap.Self.PrimaryIP(), cfg.Port)
			}
		}
	}
	return nil
}
