package protocol

import (
	"bytes"
	"testing"
)

func TestPacketRoundTripPlainAndE2EE(t *testing.T) {
	item := &ClipboardItem{
		Kind:     KindImage,
		MIMEType: "image/png",
		Data:     []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4},
	}
	item.Finalize("dev-linux", "linux", "shadowcat")

	// Plaintext packet (Tailscale WireGuard mode)
	rawPlain, err := EncodePacket(item, "default", nil)
	if err != nil {
		t.Fatalf("EncodePacket plain: %v", err)
	}
	decoded, hdr, err := DecodePacket(rawPlain, nil, DefaultMaxPayloadBytes)
	if err != nil {
		t.Fatalf("DecodePacket plain: %v", err)
	}
	if hdr.Encrypted {
		t.Fatalf("expected unencrypted header")
	}
	if decoded.Hash != item.Hash || !bytes.Equal(decoded.Data, item.Data) {
		t.Fatalf("plain round-trip mismatch")
	}

	// E2EE packet (Relay mode)
	secret, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	c, err := NewCipher(secret, "my-room")
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	rawEnc, err := EncodePacket(item, c.RoomID(), c)
	if err != nil {
		t.Fatalf("EncodePacket e2ee: %v", err)
	}

	// Relay must be able to PeekHeader without decrypting, and must NOT see plaintext data
	peek, err := PeekHeader(rawEnc)
	if err != nil {
		t.Fatalf("PeekHeader: %v", err)
	}
	if !peek.Encrypted || peek.PlainMeta != nil {
		t.Fatalf("expected encrypted zero-knowledge header, got %+v", peek)
	}
	if bytes.Contains(rawEnc, item.Data) {
		t.Fatalf("ciphertext leaked raw payload bytes")
	}

	// Decrypt with right key
	decEnc, _, err := DecodePacket(rawEnc, c, DefaultMaxPayloadBytes)
	if err != nil {
		t.Fatalf("DecodePacket e2ee: %v", err)
	}
	if decEnc.Hash != item.Hash || !bytes.Equal(decEnc.Data, item.Data) || decEnc.OriginName != "shadowcat" {
		t.Fatalf("e2ee round-trip mismatch: %+v", decEnc)
	}

	// Decrypt with wrong key must fail
	wrongCipher, _ := NewCipher("wrong-secret", "my-room")
	if _, _, err := DecodePacket(rawEnc, wrongCipher, DefaultMaxPayloadBytes); err == nil {
		t.Fatalf("expected decryption failure with wrong secret")
	}

	// Tampered ciphertext must fail authentication
	tampered := append([]byte(nil), rawEnc...)
	tampered[len(tampered)-1] ^= 0xff
	if _, _, err := DecodePacket(tampered, c, DefaultMaxPayloadBytes); err == nil {
		t.Fatalf("expected decryption failure on tampered packet")
	}
}

func TestCrossOSHashNormalization(t *testing.T) {
	hLinux := ComputeHash(KindText, "text/plain;charset=utf-8", "", []byte("hello world"))
	hMac := ComputeHash(KindText, "public.utf8-plain-text", "", []byte("hello world"))
	if hLinux != hMac {
		t.Fatalf("expected identical text hashes across Linux and macOS: %s vs %s", hLinux, hMac)
	}

	imgLinux := ComputeHash(KindImage, "image/png", "", []byte{1, 2, 3})
	imgMac := ComputeHash(KindImage, "public.png", "", []byte{1, 2, 3})
	if imgLinux != imgMac {
		t.Fatalf("expected identical PNG hashes across Linux and macOS: %s vs %s", imgLinux, imgMac)
	}
}
