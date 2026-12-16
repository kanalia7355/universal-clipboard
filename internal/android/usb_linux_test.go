package android

import (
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
