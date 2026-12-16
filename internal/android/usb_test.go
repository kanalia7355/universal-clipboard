//go:build linux || windows

package android

import (
	"bytes"
	"io"
	"testing"
)

func TestBulkSpansOperations(t *testing.T) {
	c := &usbConn{usbInterface: &usbInterface{in: 0x81, out: 2, packetSize: 512}}
	for _, size := range []int{maxPacket, maxPacket - 1, 512, 13} {
		var storage bytes.Buffer
		ends := 0
		c.bulk = func(endpoint uint32, b []byte, _ uint32) (int, error) {
			if len(b) > 16384 {
				t.Fatalf("bulk size %d", len(b))
			}
			if endpoint == c.in {
				return storage.Read(b)
			}
			if len(b) == 0 {
				ends++
			}
			if ends > 0 && len(b) > 0 {
				t.Fatal("early zero-length packet")
			}
			return storage.Write(b)
		}
		payload := bytes.Repeat([]byte{1}, size)
		if n, err := c.Write(payload); err != nil || n != size || (ends == 1) != (size%512 == 0) {
			t.Fatalf("write %d, ends %d: %v", n, ends, err)
		}
		got := make([]byte, size)
		if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("read %d: %v", size, err)
		}
	}
}

func TestUSBDrainsOnlyUntilIdle(t *testing.T) {
	c := &usbConn{usbInterface: &usbInterface{in: 0x81}}
	calls := 0
	c.bulk = func(ep uint32, buf []byte, timeout uint32) (int, error) {
		calls++
		if ep != c.in || timeout > 50 {
			t.Fatal("expected a short read")
		}
		if calls == 3 {
			return 0, errTimeout
		}
		return len(buf), nil
	}
	if err := c.drain(); err != nil || calls != 3 {
		t.Fatalf("%d calls, %v", calls, err)
	}
	if err := c.drain(); err == nil || calls > 40 {
		t.Fatal("drain must be bounded on a busy endpoint")
	}
}
