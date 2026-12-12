package iphone

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

func (t *tunnel) imageService(ctx context.Context, port uint16) (net.Conn, error) {
	c, err := t.dial(ctx, port)
	if err != nil {
		return nil, err
	}
	if err := ios.RsdCheckin(c); err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Now().Add(3 * time.Minute))
	return c, nil
}

func imageCommand(c io.ReadWriter, request dict) (dict, error) {
	codec := ios.NewPlistCodecReadWriter(c, c)
	if err := codec.Write(request); err != nil {
		return nil, err
	}
	var result dict
	if err := codec.Read(&result); err != nil {
		return nil, err
	}
	if result["Error"] != nil {
		return nil, errors.New("image command rejected")
	}
	return result, nil
}

// An absent image may have no signature field at all. Conversely, on
// iOS 27 a mounted image can have an empty signature but appear in CopyDevices.
func lookupImage(c io.ReadWriter) (bool, error) {
	result, err := imageCommand(c, dict{"Command": "LookupImage", "ImageType": "Personalized"})
	if err != nil {
		return false, err
	}
	if result["ImagePresent"] == true {
		return true, nil
	}
	if result["ImagePresent"] != false {
		switch v := result["ImageSignature"].(type) {
		case []any:
			if len(v) > 0 {
				return true, nil
			}
		case []byte:
			if len(v) > 0 {
				return true, nil
			}
		}
	}
	devices, err := imageCommand(c, dict{"Command": "CopyDevices"})
	if err != nil {
		return false, err
	}
	entries, ok := devices["EntryList"].([]any)
	if !ok {
		return false, errors.New("missing image list")
	}
	for _, raw := range entries {
		dev, _ := raw.(dict)
		if dev["DiskImageType"] == "Personalized" {
			return true, nil
		}
	}
	return false, nil
}

// Both USB and Wi-Fi expose the same image services through RSD. systemd
// reconnects after a successful mount to refresh the advertised ports.
func (t *tunnel) mountImage(ctx context.Context, ports deviceServices) error {
	log.Print("Checking for a missing Developer Disk Image.")
	c, err := t.imageService(ctx, ports.image)
	if err != nil {
		return errors.New("could not open Developer Disk Image service")
	}
	defer c.Close()
	mounted, err := lookupImage(c)
	if err != nil {
		return errors.New("could not check for a Developer Disk Image")
	}
	if mounted {
		return errors.New("mounted image lacks the pasteboard service. Update the Developer Disk Image")
	}
	assets, err := downloadImage(ctx, ports.cryptex != 0)
	if err != nil {
		return err
	}
	if ports.cryptex != 0 {
		return t.installCryptex(ctx, ports.cryptex, assets, c)
	}
	hash := sha512.Sum384(assets.image)
	cached, _ := imageCommand(c, dict{"Command": "QueryPersonalizationManifest", "ImageType": "DeveloperDiskImage", "PersonalizedImageType": "DeveloperDiskImage", "ImageSignature": hash[:]})
	ticket, _ := cached["ImageSignature"].([]byte)
	if len(ticket) == 0 {
		// An unsuccessful manifest lookup closes this service.
		c.Close()
		c, err = t.imageService(ctx, ports.image)
		if err != nil {
			return errors.New("could not reopen the image mounter")
		}
		defer c.Close()
		ids, err := imageCommand(c, dict{"Command": "QueryPersonalizationIdentifiers"})
		if err != nil {
			return errors.New("could not identify the iPhone for image signing")
		}
		identifiers, _ := ids["PersonalizationIdentifiers"].(dict)
		reply, err := imageCommand(c, dict{"Command": "QueryNonce", "PersonalizedImageType": "DeveloperDiskImage"})
		nonce, _ := reply["PersonalizationNonce"].([]byte)
		if err != nil || len(nonce) == 0 {
			return errors.New("could not obtain the image signing nonce")
		}
		params, err := assets.dmgRequest(identifiers, ports.ecid, nonce)
		if err != nil {
			return err
		}
		ticket, err = signImage(ctx, params)
		if err != nil {
			return err
		}
	}
	return assets.mountDMG(c, ticket)
}

func (a *imageAssets) mountDMG(c io.ReadWriter, ticket []byte) error {
	ack, err := imageCommand(c, dict{"Command": "ReceiveBytes", "ImageType": "Personalized", "ImageSize": len(a.image), "ImageSignature": ticket})
	if err != nil || ack["Status"] != "ReceiveBytesAck" {
		return errors.New("iPhone refused Developer Disk Image")
	}
	if _, err := io.Copy(c, bytes.NewReader(a.image)); err != nil {
		return errors.New("image upload failed")
	}
	var done dict
	if ios.NewPlistCodecReadWriter(c, c).Read(&done) != nil || done["Status"] != "Complete" {
		return errors.New("incomplete image upload")
	}
	reply, err := imageCommand(c, dict{"Command": "MountImage", "ImageType": "Personalized", "ImageSignature": ticket, "ImageTrustCache": a.trustCache})
	if err != nil || reply["Status"] != "Complete" {
		return errors.New("could not mount Developer Disk Image")
	}
	return nil
}

func hexID(v any) uint64 {
	s, _ := v.(string)
	n, _ := strconv.ParseUint(s, 0, 64)
	return n
}

func (a *imageAssets) dmgRequest(ids dict, ecid uint64, nonce []byte) (dict, error) {
	board, bok := ids["BoardId"].(uint64)
	chip, cok := ids["ChipID"].(uint64)
	if !bok || !cok || ecid == 0 {
		return nil, errors.New("missing iPhone image identifiers")
	}
	for _, identity := range a.identities {
		if hexID(identity["ApChipID"]) != chip || hexID(identity["ApBoardID"]) != board {
			continue
		}
		params := dict{
			"@ApImg4Ticket": true, "@BBTicket": true,
			"ApBoardID": board, "ApChipID": chip, "ApECID": ecid, "ApNonce": nonce,
			"ApProductionMode": true, "ApSecurityDomain": 1, "ApSecurityMode": true,
			"SepNonce": make([]byte, 20), "UID_MODE": false,
		}
		for key, value := range ids {
			if strings.HasPrefix(key, "Ap,") {
				params[key] = value
			}
		}
		manifest, _ := identity["Manifest"].(dict)
		for _, name := range []string{"PersonalizedDMG", "LoadableTrustCache"} {
			entry, _ := manifest[name].(dict)
			// The pinned image's production, secure restore rules set both flags.
			component := dict{"Digest": entry["Digest"], "EPRO": true, "ESEC": true, "Trusted": true}
			if name == "PersonalizedDMG" {
				component["Name"] = "DeveloperDiskImage"
			}
			params[name] = component
		}
		return params, nil
	}
	return nil, errors.New("Developer Disk Image does not support this iPhone")
}
