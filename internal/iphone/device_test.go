package iphone

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

func TestUSBSelection(t *testing.T) {
	usb := ios.DeviceEntry{Properties: ios.DeviceProperties{ConnectionType: "USB", SerialNumber: "one"}}
	wifi := ios.DeviceEntry{Properties: ios.DeviceProperties{ConnectionType: "Network", SerialNumber: "two"}}
	other := wifi
	other.Properties.ConnectionType = "USB"
	for _, tc := range []struct {
		devices   []ios.DeviceEntry
		id, want  string
		ambiguous bool
	}{
		{[]ios.DeviceEntry{wifi}, "", "", false},
		{[]ios.DeviceEntry{wifi, usb}, "", "one", false},
		{[]ios.DeviceEntry{usb, other}, "", "", true},
		{[]ios.DeviceEntry{usb, other}, "two", "two", false},
		{[]ios.DeviceEntry{usb}, "two", "", false},
	} {
		d, err := usbPhone(tc.devices, tc.id)
		if d.Properties.SerialNumber != tc.want || (err != nil) != tc.ambiguous {
			t.Fatalf("%v: %v %v", tc, d, err)
		}
	}
}

func TestTrustedUSBSetup(t *testing.T) {
	// Serve a paired usbmuxd device and its lockdown requests over a private socket.
	path := filepath.Join(t.TempDir(), "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	settings := make(chan bool, 2)
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				mux := ios.NewUsbMuxConnection(ios.NewDeviceConnectionWithConn(c))
				for {
					msg, err := mux.ReadMessage()
					if err != nil {
						return
					}
					req, _ := ios.ParsePlist(msg.Payload)
					switch req["MessageType"] {
					case "ListDevices":
						mux.Send(dict{"DeviceList": []any{dict{"Properties": dict{"ConnectionType": "USB", "SerialNumber": "one"}}}})
					case "ReadPairRecord":
						mux.Send(ios.PairRecordData{PairRecordData: ios.ToPlistBytes(ios.PairRecord{HostID: "paired"})})
					case "Connect":
						mux.Send(dict{"Number": 0})
						phone := ios.NewPlistCodecReadWriter(c, c)
						for {
							var r dict
							if phone.Read(&r) != nil {
								return
							}
							switch r["Request"] {
							case "StartSession":
								phone.Write(dict{"SessionID": "test"})
							case "GetValue":
								values := dict{"ProductType": "iPhone", "UniqueDeviceID": "one", "DeveloperModeStatus": true}
								phone.Write(dict{"Value": values[r["Key"].(string)]})
							case "SetValue":
								if r["Key"] != "EnableWifiConnections" || r["Domain"] != "com.apple.mobile.wireless_lockdown" {
									t.Error("unexpected setting")
								}
								settings <- r["Value"].(bool)
								phone.Write(dict{"Request": "SetValue"})
							case "StopSession":
								phone.Write(dict{"Request": "StopSession"})
								return
							}
						}
					}
				}
			}()
		}
	}()
	for _, wifi := range []bool{false, true} {
		id, err := Pair(t.Context(), "", wifi)
		if err != nil || id != "one" {
			t.Fatalf("id=%q err=%v", id, err)
		}
		if wifi && (len(settings) != 1 || !<-settings) {
			t.Fatal("Wi-Fi was not enabled")
		}
		if len(settings) != 0 {
			t.Fatal("unexpected Wi-Fi change")
		}
	}
	if err := DisableWifi(t.Context(), "one"); err != nil || len(settings) != 1 || <-settings {
		t.Fatalf("disable: %v", err)
	}
	if _, err := Pair(t.Context(), "other", true); err == nil {
		t.Fatal("accepted different device")
	}
}

func TestWaitCanceled(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+filepath.Join(t.TempDir(), "absent"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitUSB(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTunnelPacketBoundaries(t *testing.T) {
	packet := make([]byte, 100)
	packet[0] = 0x60
	binary.BigEndian.PutUint16(packet[4:], 60)
	data := bytes.Repeat(packet, 2)
	for _, r := range []io.Reader{bytes.NewReader(data), iotest.OneByteReader(bytes.NewReader(data))} {
		for range 2 {
			got, err := readPacket(r, 1280)
			if err != nil || !bytes.Equal(got, packet) {
				t.Fatalf("packet length %d, err=%v", len(got), err)
			}
		}
	}
	if _, err := readPacket(bytes.NewReader(packet), 80); err == nil {
		t.Fatal("accepted oversized packet")
	}
}

func TestWirelessHeartbeat(t *testing.T) {
	client, device := net.Pipe()
	defer device.Close()
	device.SetDeadline(time.Now().Add(time.Second))
	go answerHeartbeat(client)
	codec := ios.NewPlistCodecReadWriter(device, device)
	for range 3 {
		if err := codec.Write(dict{"Command": "Marco"}); err != nil {
			t.Fatal(err)
		}
		var reply dict
		if err := codec.Read(&reply); err != nil || reply["Command"] != "Polo" {
			t.Fatalf("heartbeat %v, %v", reply, err)
		}
	}
}

func TestCancelStalledUSB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := waitUSB(ctx, ""); done <- err }()
	listener.(*net.UnixListener).SetDeadline(time.Now().Add(2 * time.Second))
	c, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waitUSB blocked on usbmuxd")
	}
}

func TestWifiRequiresAcknowledgment(t *testing.T) {
	for _, reply := range []dict{{}, {"Request": "GetValue"}, {"Request": "SetValue", "Error": "Rejected"}} {
		host, peer := net.Pipe()
		host.SetDeadline(time.Now().Add(time.Second))
		go func() {
			defer peer.Close()
			codec := ios.NewPlistCodecReadWriter(peer, peer)
			var req dict
			codec.Read(&req)
			codec.Write(reply)
		}()
		if err := setWifi(ios.NewLockDownConnection(ios.NewDeviceConnectionWithConn(host)), true); err == nil {
			t.Fatal("accepted", reply)
		}
		host.Close()
	}
}

func TestServicePortRange(t *testing.T) {
	services := dict{boardService: dict{"Port": "65536"}, notificationService: dict{"Port": "65535"}}
	ports, err := servicePorts(dict{"MessageType": "Handshake", "Properties": dict{"UniqueDeviceID": "phone"}, "Services": services}, "phone")
	if err != nil || ports.board != 0 || ports.notifications != 65535 {
		t.Fatal(ports, err)
	}
}

func TestStalledMuxFallsBackToSavedPair(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "mux")
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := filepath.Join(home, ".local/share/pymobiledevice3")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.plist"), ios.ToPlistBytes(ios.PairRecord{HostID: "saved"}), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	done := make(chan ios.PairRecord, 1)
	go func() { record, _ := pairRecord(ctx, "fixture"); done <- record }()
	listener.(*net.UnixListener).SetDeadline(time.Now().Add(time.Second))
	c, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case record := <-done:
		if record.HostID != "saved" {
			t.Fatal("missing fallback record")
		}
	case <-time.After(time.Second):
		t.Fatal("ReadPair did not respect context")
	}
}

func TestWaitTimeoutNamesMuxError(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "tcp://127.0.0.1:not-a-port")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := waitUSB(ctx, "")
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" {
		t.Fatalf("got %v, want the usbmuxd dial error", err)
	}
}
