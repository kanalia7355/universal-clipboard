package iphone

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/xpc"
	"golang.org/x/net/http2"
)

func TestLookupImage(t *testing.T) {
	for _, tc := range []struct {
		lookup  dict
		devices []any
		want    bool
	}{
		{dict{"ImagePresent": false}, []any{}, false},
		{dict{"ImageSignature": []any{}}, []any{dict{"DiskImageType": "Personalized"}}, true},
		{dict{"ImageSignature": []any{[]byte{1}}}, nil, true},
	} {
		var replies bytes.Buffer
		codec := ios.NewPlistCodecReadWriter(nil, &replies)
		if err := codec.Write(tc.lookup); err != nil {
			t.Fatal(err)
		}
		if tc.devices != nil {
			if err := codec.Write(dict{"EntryList": tc.devices}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := lookupImage(struct {
			io.Reader
			io.Writer
		}{&replies, io.Discard})
		if err != nil || got != tc.want {
			t.Fatalf("lookup %v: mounted %v, %v", tc.lookup, got, err)
		}
	}
}

func TestImageSelection(t *testing.T) {
	for _, tc := range []struct {
		version  string
		features []any
		want     uint16
	}{
		{"26.4", nil, 0}, {"27.0", nil, 123}, {"27.1", []any{"CryptexInstall"}, 123}, {"27.1", []any{"Other"}, 0},
	} {
		reply := dict{"MessageType": "Handshake", "Properties": dict{"UniqueDeviceID": "phone", "OSVersion": tc.version},
			"Services": dict{"com.apple.security.cryptexd.remote": dict{"Port": "123", "Properties": dict{"Features": tc.features}}}}
		ports, err := servicePorts(reply, "phone")
		if err != nil || ports.cryptex != tc.want {
			t.Fatalf("%v: %+v %v", tc, ports, err)
		}
	}
}

func TestCryptexSigning(t *testing.T) {
	id := dict{"Cryptex1,ChipID": "0xFF10", "Cryptex1,ProductClass": "0xF2", "Manifest": dict{"Cryptex1,GenericDmg": dict{}, "Cryptex1,GenericVolume": dict{"Info": dict{"Personalize": true}, "Digest": []byte{1}}}}
	ids := dict{"img4_chip_chip": int64(1), "img4_chip_ecid": uint64(2), "img4_chip_cpro": true}
	blob := []byte{0, 0, 3, 4, 0, 0, 2, 0, 0, 0}
	params, err := cryptexRequest(id, ids, blob)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(params["Cryptex1,UDID"].([]byte), []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 2}) || !bytes.Equal(params["Cryptex1,Nonce"].([]byte), []byte{3, 4}) || params["Cryptex1,ChipID"] != uint64(0xFF10) || params["Cryptex1,GenericDmg"] != nil || params["Cryptex1,GenericVolume"] == nil {
		t.Fatal(params)
	}
	if _, err := cryptexRequest(id, ids, blob[:7]); err == nil {
		t.Fatal("accepted truncated nonce")
	}
}

func TestCryptexTransfer(t *testing.T) {
	var fromPhone, toPhone bytes.Buffer
	peer := http2.NewFramer(&fromPhone, &toPhone)
	peer.WriteWindowUpdate(0, 1<<20)
	peer.WriteWindowUpdate(5, 1<<20)
	client := remoteXPC{frames: http2.NewFramer(&toPhone, &fromPhone), connectionWindow: 65535, initialWindow: 65535, windows: map[uint32]int{1: 65535}}
	files := []transfer{{"image", bytes.Repeat([]byte{3}, 70000)}, {"im4m", []byte("ticket")}}
	if err := client.sendInstall(dict{"auth": uint64(0)}, files); err != nil {
		t.Fatal(err)
	}
	streams := map[uint32]*bytes.Buffer{1: {}, 5: {}, 7: {}}
	for toPhone.Len() > 0 {
		frame, err := peer.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := frame.(*http2.DataFrame); ok {
			streams[data.StreamID].Write(data.Data())
		}
	}
	msg, err := xpc.DecodeMessage(streams[1])
	if err != nil || msg.Body["routine"] != "install" {
		t.Fatalf("bad request: %v %v", msg, err)
	}
	for i, f := range files {
		id := uint64(i + 1)
		descriptor := msg.Body["argv"].(dict)[f.name].(xpc.FileTransfer)
		data := streams[uint32(5+i*2)]
		// DecodeMessage discards the wrapper ID, so check the wire value.
		wireID := binary.LittleEndian.Uint64(data.Bytes()[16:])
		open, err := xpc.DecodeMessage(data)
		if err != nil || descriptor.MsgId != id || descriptor.TransferSize != uint64(len(f.data)) || !open.IsFileOpen() || wireID != id || !bytes.Equal(data.Bytes(), f.data) {
			t.Fatalf("bad transfer %s: %v %v %v", f.name, descriptor, open, err)
		}
	}
}

func TestPersonalizedDMG(t *testing.T) {
	manifest := dict{"PersonalizedDMG": dict{"Digest": []byte{2}}, "LoadableTrustCache": dict{"Digest": []byte{3}}}
	a := imageAssets{image: []byte("dmg"), trustCache: []byte("cache"), identities: []dict{{"ApChipID": "0x10", "ApBoardID": "0x12", "Manifest": manifest}}}
	params, err := a.dmgRequest(dict{"ChipID": uint64(16), "BoardId": uint64(18)}, 123, []byte{1})
	if err != nil || params["PersonalizedDMG"].(dict)["Name"] != "DeveloperDiskImage" {
		t.Fatal(params, err)
	}
	var replies, requests bytes.Buffer
	codec := ios.NewPlistCodecReadWriter(&requests, &replies)
	for _, status := range []string{"ReceiveBytesAck", "Complete", "Complete"} {
		if err := codec.Write(dict{"Status": status}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.mountDMG(struct {
		io.Reader
		io.Writer
	}{&replies, &requests}, []byte("ticket")); err != nil {
		t.Fatal(err)
	}
	var receive, mount dict
	if codec.Read(&receive) != nil || receive["Command"] != "ReceiveBytes" || !bytes.Equal(requests.Next(3), a.image) || codec.Read(&mount) != nil || mount["Command"] != "MountImage" || !bytes.Equal(mount["ImageTrustCache"].([]byte), a.trustCache) {
		t.Fatal(receive, mount)
	}
}

func TestImageComponentCache(t *testing.T) {
	const payload = "verified image"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	path := filepath.Join(t.TempDir(), "build", "variant", "image")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, payload) }))
	defer server.Close()
	load := func() {
		t.Helper()
		data, err := imageComponent(t.Context(), path, server.URL, digest)
		if err != nil || string(data) != payload {
			t.Fatal(string(data), err)
		}
	}
	load()
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	load()
	server.Close()
	load()
	if _, err := imageComponent(t.Context(), path, server.URL, "wrong"); err == nil {
		t.Fatal("used cache with unexpected digest")
	}
}

func TestClearStaleDDI(t *testing.T) {
	const ddi = "com.apple.MobileAsset.DDI"
	for _, tc := range []struct {
		identifier   string
		present      any
		remove, fail bool
	}{
		{"other", nil, false, false}, {ddi, nil, false, true}, {ddi, true, false, true}, {ddi, false, true, false},
	} {
		var replies bytes.Buffer
		if tc.present != nil {
			codec := ios.NewPlistCodecReadWriter(nil, &replies)
			if err := codec.Write(dict{"ImagePresent": tc.present}); err != nil {
				t.Fatal(err)
			}
			if err := codec.Write(dict{"EntryList": []any{}}); err != nil {
				t.Fatal(err)
			}
		}
		removed := false
		err := clearStaleDDI(struct {
			io.Reader
			io.Writer
		}{&replies, io.Discard}, func(routine string, args dict) (dict, error) {
			if routine == "copy-installed" {
				return dict{"remote-cryptex-array": []any{dict{"remote-cryptex-identifier": tc.identifier}}}, nil
			}
			if routine != "uninstall" || args["remote-cryptex-identifier"] != ddi {
				t.Fatalf("unexpected call %s %v", routine, args)
			}
			removed = true
			return nil, nil
		})
		if removed != tc.remove || (err != nil) != tc.fail {
			t.Fatalf("%+v removed %v, err %v", tc, removed, err)
		}
	}
}
