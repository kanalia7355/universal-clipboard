package tailscale

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Peer describes a machine on the user's Tailscale tailnet.
type Peer struct {
	HostName     string   `json:"host_name"`
	DNSName      string   `json:"dns_name"`
	OS           string   `json:"os"`
	Online       bool     `json:"online"`
	TailscaleIPs []string `json:"tailscale_ips"`
	UserID       int64    `json:"user_id"`
}

// PrimaryIP returns the first IPv4 Tailscale address (100.x.y.z), or the first IP if only IPv6.
func (p Peer) PrimaryIP() string {
	for _, ip := range p.TailscaleIPs {
		if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
			return ip
		}
	}
	if len(p.TailscaleIPs) > 0 {
		return p.TailscaleIPs[0]
	}
	return ""
}

// Snapshot is a point-in-time view of the local tailnet.
type Snapshot struct {
	Self      Peer
	Peers     []Peer
	FetchedAt time.Time
}

type statusJSON struct {
	BackendState string `json:"BackendState"`
	Self         struct {
		HostName     string   `json:"HostName"`
		DNSName      string   `json:"DNSName"`
		OS           string   `json:"OS"`
		Online       bool     `json:"Online"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		UserID       int64    `json:"UserID"`
	} `json:"Self"`
	Peer map[string]struct {
		HostName     string   `json:"HostName"`
		DNSName      string   `json:"DNSName"`
		OS           string   `json:"OS"`
		Online       bool     `json:"Online"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		UserID       int64    `json:"UserID"`
	} `json:"Peer"`
}

// Discoverer queries the local Tailscale CLI and caches same-user peer identities.
type Discoverer struct {
	binPath string

	mu         sync.RWMutex
	snapshot   *Snapshot
	allowedIPs map[string]Peer
}

// FindBinary locates the tailscale CLI on Linux and macOS (including Tailscale.app bundle).
func FindBinary() string {
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p
	}
	candidates := []string{
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/opt/homebrew/bin/tailscale",
		"/usr/local/bin/tailscale",
		"/usr/bin/tailscale",
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// NewDiscoverer creates a Tailscale peer discoverer.
func NewDiscoverer() *Discoverer {
	return &Discoverer{
		binPath:    FindBinary(),
		allowedIPs: make(map[string]Peer),
	}
}

// Available reports whether the tailscale CLI was found.
func (d *Discoverer) Available() bool {
	return d.binPath != ""
}

// Refresh queries `tailscale status --json` and updates the cached peer table.
func (d *Discoverer) Refresh(ctx context.Context) (*Snapshot, error) {
	if d.binPath == "" {
		d.binPath = FindBinary()
		if d.binPath == "" {
			return nil, errors.New("tailscale CLI not found")
		}
	}

	rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(rctx, d.binPath, "status", "--json").Output()
	if err != nil {
		return nil, err
	}

	var raw statusJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}

	snap := &Snapshot{
		Self: Peer{
			HostName:     raw.Self.HostName,
			DNSName:      strings.TrimSuffix(raw.Self.DNSName, "."),
			OS:           raw.Self.OS,
			Online:       true,
			TailscaleIPs: raw.Self.TailscaleIPs,
			UserID:       raw.Self.UserID,
		},
		FetchedAt: time.Now(),
	}

	allowed := make(map[string]Peer)
	for _, ip := range snap.Self.TailscaleIPs {
		allowed[ip] = snap.Self
	}
	for _, p := range raw.Peer {
		peer := Peer{
			HostName:     p.HostName,
			DNSName:      strings.TrimSuffix(p.DNSName, "."),
			OS:           p.OS,
			Online:       p.Online,
			TailscaleIPs: p.TailscaleIPs,
			UserID:       p.UserID,
		}
		snap.Peers = append(snap.Peers, peer)
		if snap.Self.UserID != 0 && peer.UserID == snap.Self.UserID {
			for _, ip := range peer.TailscaleIPs {
				allowed[ip] = peer
			}
		}
	}

	d.mu.Lock()
	d.snapshot = snap
	d.allowedIPs = allowed
	d.mu.Unlock()
	return snap, nil
}

// Snapshot returns the most recently fetched Tailnet snapshot.
func (d *Discoverer) Snapshot() *Snapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.snapshot
}

// SameUserSyncPeers returns online peers owned by the same Tailscale user that can run a desktop daemon (linux/macOS/windows).
func (d *Discoverer) SameUserSyncPeers(exclude []string) []Peer {
	d.mu.RLock()
	snap := d.snapshot
	d.mu.RUnlock()
	if snap == nil {
		return nil
	}

	excl := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		excl[strings.ToLower(strings.TrimSpace(e))] = true
	}

	var out []Peer
	for _, p := range snap.Peers {
		if snap.Self.UserID != 0 && p.UserID != snap.Self.UserID {
			continue
		}
		if !p.Online {
			continue
		}
		osLower := strings.ToLower(p.OS)
		// iOS devices sync automatically via macOS Universal Clipboard or call our HTTP endpoint directly;
		// they don't listen on a background TCP server port.
		if osLower == "ios" {
			continue
		}
		if excl[strings.ToLower(p.HostName)] || excl[strings.ToLower(p.DNSName)] || excl[p.PrimaryIP()] {
			continue
		}
		if p.PrimaryIP() != "" {
			out = append(out, p)
		}
	}
	return out
}

// IsSameUserIP reports whether remoteAddr belongs to the same Tailscale user (including iOS devices) or loopback.
func (d *Discoverer) IsSameUserIP(ctx context.Context, remoteAddr string) (Peer, bool) {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return Peer{HostName: "localhost", OS: "local"}, true
	}

	d.mu.RLock()
	peer, ok := d.allowedIPs[host]
	snap := d.snapshot
	d.mu.RUnlock()
	if ok {
		return peer, true
	}

	// Refresh once on cache miss (e.g., a newly joined iPhone or laptop)
	if snap == nil || time.Since(snap.FetchedAt) > 5*time.Second {
		if _, err := d.Refresh(ctx); err == nil {
			d.mu.RLock()
			peer, ok = d.allowedIPs[host]
			d.mu.RUnlock()
			if ok {
				return peer, true
			}
		}
	}
	return Peer{}, false
}
