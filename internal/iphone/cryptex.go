package iphone

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/danielpaulus/go-ios/ios/xpc"
	"golang.org/x/net/http2"
)

// Each cryptexd operation uses a fresh RemoteXPC connection.
func (t *tunnel) cryptex(ctx context.Context, port uint16, routine string, args dict, files ...transfer) (dict, error) {
	c, err := t.dial(ctx, port)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	x, err := connectXPC(c, 3)
	if err != nil {
		return nil, err
	}
	var reply dict
	if len(files) == 0 {
		reply, err = x.request(dict{"routine": routine, "argv": args})
	} else {
		c.SetDeadline(time.Now().Add(3 * time.Minute))
		if err := x.sendInstall(args, files); err != nil {
			return nil, err
		}
		reply, err = x.receive()
	}
	if err != nil {
		return nil, err
	}
	if code := reply["error"]; reply["cferr"] != nil || (code != nil && code != int64(0) && code != uint64(0)) {
		return nil, errors.New("iPhone rejected " + routine)
	}
	result, _ := reply["argv"].(dict)
	return result, nil
}

func (a *imageAssets) cryptexIdentity() dict {
	for _, identity := range a.identities {
		info, _ := identity["Info"].(dict)
		variant, _ := info["Variant"].(string)
		if strings.HasSuffix(variant, "Developer Disk Image Cryptex") {
			return identity
		}
	}
	return nil
}

// Unmounting a DDI can leave its registration behind, blocking installation.
// Recheck the mount after downloading, before removing that registration.
func clearStaleDDI(mounter io.ReadWriter, invoke func(string, dict) (dict, error)) error {
	const ddi = "com.apple.MobileAsset.DDI"
	installed, err := invoke("copy-installed", dict{})
	if err != nil {
		return errors.New("could not check installed Cryptex images")
	}
	entries, _ := installed["remote-cryptex-array"].([]any)
	for _, raw := range entries {
		entry, _ := raw.(dict)
		if entry["remote-cryptex-identifier"] != ddi {
			continue
		}
		if mounted, err := lookupImage(mounter); err != nil || mounted {
			return errors.New("cannot confirm the Developer Disk Image is unmounted")
		}
		if _, err := invoke("uninstall", dict{"remote-cryptex-identifier": ddi}); err != nil {
			return errors.New("could not remove the unmounted Developer Disk Image")
		}
		break
	}
	return nil
}

func (t *tunnel) installCryptex(ctx context.Context, port uint16, assets *imageAssets, mounter io.ReadWriter) error {
	id := assets.cryptexIdentity()
	if id == nil {
		return errors.New("missing Developer Disk Image Cryptex identity")
	}
	invoke := func(routine string, args dict) (dict, error) {
		return t.cryptex(ctx, port, routine, args)
	}
	if err := clearStaleDDI(mounter, invoke); err != nil {
		return err
	}
	ids, err := invoke("read-personalization-id", dict{})
	if err != nil {
		return errors.New("could not identify the iPhone for Cryptex signing")
	}
	response, err := invoke("get-nonce", dict{"nonce-domain-handle": id["Cryptex1,NonceDomain"]})
	if err != nil {
		return errors.New("could not get the Cryptex nonce")
	}
	blob, _ := response["nonce"].([]byte)
	params, err := cryptexRequest(id, ids, blob)
	if err != nil {
		return err
	}
	ticket, err := signImage(ctx, params)
	if err != nil {
		return err
	}
	props := dict{"MountedCryptex": false, "Cryptex1,PreauthVersion": id["Cryptex1,PreauthorizationVersion"]}
	for _, key := range []string{"Cryptex1,UseProductClass", "Cryptex1,SubType", "Cryptex1,NonceDomain", "Cryptex1,Version"} {
		props[key] = id[key]
	}
	args := dict{
		"auth": uint64(0), "client-version": uint64(3), "cryptex1-properties": props,
		"image-type-index": int64(10), "nonce-persistence": uint64(1), "persistence": uint64(2),
	}
	_, err = t.cryptex(ctx, port, "install", args,
		transfer{"image", assets.image}, transfer{"trustcache", assets.trustCache},
		transfer{"im4m", ticket}, transfer{"info", assets.info}, transfer{"volumehash", assets.volumeHash},
	)
	if err != nil {
		return errors.New("could not install the Developer Disk Image Cryptex")
	}
	return nil
}

func chipNumber(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case int64:
		return uint64(n)
	}
	return 0
}

func cryptexRequest(id, ids dict, blob []byte) (dict, error) {
	chip, ecid := chipNumber(ids["img4_chip_chip"]), chipNumber(ids["img4_chip_ecid"])
	if chip == 0 || ecid == 0 || ids["img4_chip_cpro"] == nil {
		return nil, errors.New("missing Cryptex identifiers")
	}
	// The nonce has a two-byte prefix and its length is stored at the end.
	if len(blob) < 6 {
		return nil, errors.New("missing Cryptex nonce")
	}
	size := int(binary.LittleEndian.Uint32(blob[len(blob)-4:]))
	if size <= 0 || size > len(blob)-6 {
		return nil, errors.New("invalid Cryptex nonce")
	}
	udid := binary.BigEndian.AppendUint64(nil, chip)
	udid = binary.BigEndian.AppendUint64(udid, ecid)
	params := dict{
		"@Cryptex1,Ticket": true, "Cryptex1,ChipID": hexID(id["Cryptex1,ChipID"]),
		"Cryptex1,ProductClass": hexID(id["Cryptex1,ProductClass"]),
		"Cryptex1,Nonce":        blob[2 : 2+size], "Cryptex1,ProductionMode": ids["img4_chip_cpro"] == true || chipNumber(ids["img4_chip_cpro"]) == 1,
		"Cryptex1,UDID": udid, "Cryptex1,UniqueTagList": []byte{},
	}
	for _, key := range []string{"Cryptex1,Type", "Cryptex1,SubType", "Cryptex1,UseProductClass", "Cryptex1,NonceDomain", "Cryptex1,Version", "Cryptex1,PreauthorizationVersion"} {
		params[key] = id[key]
	}
	manifest, _ := id["Manifest"].(dict)
	for key, raw := range manifest {
		entry, _ := raw.(dict)
		info, _ := entry["Info"].(dict)
		if strings.HasPrefix(key, "Cryptex1,") && info["Personalize"] == true {
			params[key] = dict{"Digest": entry["Digest"]}
		}
	}
	return params, nil
}

type transfer struct {
	name string
	data []byte
}

// go-ios decodes XPC file transfers but only encodes ordinary dictionaries.
// Append the additional entries to the end of the encoded dictionary.
func appendEntry(d []byte, key string, value []byte) []byte {
	le := binary.LittleEndian
	d = append(d, key...)
	d = append(d, make([]byte, 4-len(key)%4)...)
	d = append(d, value...)
	le.PutUint32(d[4:], uint32(len(d)-8))
	le.PutUint32(d[8:], le.Uint32(d[8:])+1)
	return d
}

func installMessage(args dict, files []transfer) ([]byte, error) {
	const header = 32 // 24-byte XPC wrapper followed by body magic and version
	var root, argv bytes.Buffer
	msg := xpc.Message{Flags: xpc.AlwaysSetFlag | xpc.DataFlag | xpc.HeartbeatRequestFlag, Id: 1, Body: dict{"routine": "install"}}
	if err := xpc.EncodeMessage(&root, msg); err != nil {
		return nil, err
	}
	if err := xpc.EncodeMessage(&argv, xpc.Message{Body: args}); err != nil {
		return nil, err
	}
	d := argv.Bytes()[header:]
	le := binary.LittleEndian
	for i, file := range files {
		var size bytes.Buffer
		if err := xpc.EncodeMessage(&size, xpc.Message{Body: dict{"s": uint64(len(file.data))}}); err != nil {
			return nil, err
		}
		value := le.AppendUint32(nil, 0x1a000) // XPC_TYPE_FILE_TRANSFER
		value = le.AppendUint64(value, uint64(i+1))
		value = append(value, size.Bytes()[header:]...)
		d = appendEntry(d, file.name, value)
	}
	body := appendEntry(root.Bytes()[header:], "argv", d)
	data := append(root.Bytes()[:header], body...)
	le.PutUint64(data[8:], uint64(len(data)-24))
	return data, nil
}

func (x *remoteXPC) sendInstall(args dict, files []transfer) error {
	msg, err := installMessage(args, files)
	if err != nil {
		return err
	}
	if err = x.writeData(1, msg); err != nil {
		return err
	}
	// The file preamble and payload share flow control. The peer acknowledges
	// a file only after receiving its bytes on the matching odd-numbered stream.
	for i, file := range files {
		stream := uint32(5 + 2*i)
		x.windows[stream] = x.initialWindow
		if err := x.frames.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, EndHeaders: true}); err != nil {
			return err
		}
		if err := x.send(stream, xpc.Message{Flags: xpc.AlwaysSetFlag | xpc.FileOpenFlag, Id: uint64(i + 1)}); err != nil {
			return err
		}
		if err := x.writeData(stream, file.data); err != nil {
			return err
		}
		if err := x.frames.WriteData(stream, true, nil); err != nil {
			return err
		}
		delete(x.windows, stream)
	}
	return nil
}
