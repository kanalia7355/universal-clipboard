package android

import (
	"bytes"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestUSBDiscovery(t *testing.T) {
	root := t.TempDir()
	devices := t.TempDir()
	for name, v := range map[string]string{
		"serial": "USB-test", "busnum": "1", "devnum": "8",
		"iface/bInterfaceClass": "ff", "iface/bInterfaceSubClass": "42", "iface/bInterfaceProtocol": "01", "iface/bInterfaceNumber": "03",
		"iface/ep_81/type": "Bulk", "iface/ep_81/bEndpointAddress": "81",
		"iface/ep_02/type": "Bulk", "iface/ep_02/bEndpointAddress": "02", "iface/ep_02/wMaxPacketSize": "0200",
	} {
		path := filepath.Join(devices, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(devices, "iface"), filepath.Join(root, "1-2:1.3")); err != nil {
		t.Fatal(err)
	}
	list := usbDevices(root)
	if len(list) != 1 || list[0].transport != "USB-test" || list[0].network() {
		t.Fatalf("discovered %+v", list)
	}
	if got := *list[0].usb; got != (usbInterface{path: "/dev/bus/usb/001/008", number: 3, in: 0x81, out: 2, packetSize: 512}) {
		t.Errorf("unexpected interface: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(devices, "iface/bInterfaceProtocol"), []byte("02"), 0600); err != nil {
		t.Fatal(err)
	}
	if len(usbDevices(root)) != 0 {
		t.Fatal("selected unrelated USB interface")
	}
}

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
			return 0, unix.ETIMEDOUT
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
