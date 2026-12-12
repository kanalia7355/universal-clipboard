package tailscale

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestLocalStatus(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tailscaled.sock")
	t.Setenv("TS_SOCKET", socket)
	t.Setenv("PATH", "")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "local-tailscaled.sock" || r.URL.Path != "/localapi/v0/status" || r.Method != "GET" {
			t.Errorf("unexpected request %v", r)
		}
		w.Write([]byte(`{"Self":{"UserID":5},"Peer":{"mine":{"UserID":5,"HostName":"laptop","Online":true,"TailscaleIPs":["100.64.0.2"]},"other":{"UserID":7,"Online":true,"TailscaleIPs":["100.64.0.3"]}}}`))
	})}
	go srv.Serve(l)
	defer srv.Close()
	d := NewDiscoverer()
	if !d.Available() {
		t.Fatal("socket unavailable")
	}
	if _, err := d.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if peers := d.SameUserSyncPeers(nil); len(peers) != 1 || peers[0].HostName != "laptop" {
		t.Fatalf("wrong peers: %v", peers)
	}
}
