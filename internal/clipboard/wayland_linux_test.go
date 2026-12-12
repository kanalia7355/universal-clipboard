package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func controlPair(t *testing.T) (wlControl, wlControl) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) wlControl {
		f := os.NewFile(uintptr(fd), "control")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		return wlControl{c.(*net.UnixConn)}
	}
	return conn(pair[0]), conn(pair[1])
}

func TestWaylandIgnoresPrimaryAndPreservesSensitiveMarker(t *testing.T) {
	c, source := controlPair(t)
	for _, event := range []struct {
		id, op uint32
		data   []byte
	}{
		{wlDevice, 0, wlWords(20)}, {20, 0, wlString("text/plain")}, {wlDevice, 3, wlWords(20)},
		{wlDevice, 0, wlWords(21)}, {21, 0, wlString("text/plain")}, {21, 0, wlString("x-kde-passwordManagerHint")}, {wlDevice, 1, wlWords(21)},
	} {
		if err := source.request(event.id, event.op, event.data, nil); err != nil {
			t.Fatal(err)
		}
	}
	id, formats, err := c.offer()
	if err != nil || id != 21 || formats["x-kde-passwordmanagerhint"] != "x-kde-passwordManagerHint" {
		t.Fatalf("offer %d %v: %v", id, formats, err)
	}
}

func TestWaylandReadBounds(t *testing.T) {
	c, source := controlPair(t)
	for _, tc := range []struct {
		name, data string
		want       error
	}{
		{"stalled", "", context.Canceled}, {"oversized", "12345", errSelectionTooLarge}, {"recovery", "1234", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				got, err := c.receive(ctx, 20, "text/plain", 4)
				if err == nil && string(got) != tc.data {
					err = errors.New("wrong data")
				}
				done <- err
			}()
			// Hold the source's write end open across cancellation to simulate
			// a clipboard owner that never responds.
			var buf [256]byte
			oob := make([]byte, unix.CmsgSpace(4))
			_, n, _, _, err := source.ReadMsgUnix(buf[:], oob)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := unix.ParseSocketControlMessage(oob[:n])
			if err != nil || len(msg) != 1 {
				t.Fatal("missing offer pipe")
			}
			fds, err := unix.ParseUnixRights(&msg[0])
			if err != nil || len(fds) != 1 {
				t.Fatal("missing write descriptor")
			}
			w := os.NewFile(uintptr(fds[0]), "source")
			defer w.Close()
			if tc.data == "" {
				cancel()
			} else {
				if _, err := w.WriteString(tc.data); err != nil {
					t.Fatal(err)
				}
				if tc.want == nil {
					w.Close()
				}
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			case <-time.After(time.Second):
				t.Fatal("source blocked reader")
			}
		})
	}
}

func TestWaylandWatchSkipsInitialAndPrimary(t *testing.T) {
	c, source := controlPair(t)
	ch := make(chan ChangeEvent, 4)
	done := make(chan error, 1)
	go func() { done <- c.watch(ch) }()
	var req [3]uint32
	if err := binary.Read(source, binary.NativeEndian, &req); err != nil || req != [3]uint32{wlDisplay, 12 << 16, wlReady} {
		t.Fatal("no sync request")
	}
	for _, ev := range []struct{ device, op, offer uint32 }{
		{wlDevice, 1, 20}, {wlReady, 0, 0}, {wlDevice, 3, 21}, {wlDevice, 1, 22}, {wlDevice, 2, 0},
	} {
		if err := source.request(ev.device, ev.op, wlWords(ev.offer), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != io.EOF || len(ch) != 1 {
		t.Fatalf("watch sent %d notifications, err %v", len(ch), err)
	}
}
