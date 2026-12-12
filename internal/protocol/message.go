package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Kind identifies the clipboard payload category.
type Kind string

const (
	KindText  Kind = "text"
	KindImage Kind = "image"
	KindFile  Kind = "file"
)

const (
	packetVersion byte = 1
	// DefaultMaxPayloadBytes limits clipboard payloads to 50 MiB by default.
	DefaultMaxPayloadBytes = 50 << 20
)

var packetMagic = [4]byte{'U', 'C', 'L', 'P'}

// ClipboardItem is the normalized cross-platform clipboard representation.
type ClipboardItem struct {
	ID            string `json:"id"`
	OriginID      string `json:"origin_id"`
	OriginOS      string `json:"origin_os"`
	OriginName    string `json:"origin_name"`
	Timestamp     int64  `json:"timestamp"`
	Kind          Kind   `json:"kind"`
	MIMEType      string `json:"mime_type"`
	Filename      string `json:"filename,omitempty"`
	HTML          string `json:"html,omitempty"`
	Hash          string `json:"hash"`
	ViaContinuity bool   `json:"via_continuity,omitempty"`
	Data          []byte `json:"-"`
}

// ComputeHash produces a deterministic content hash independent of origin/timestamp.
func ComputeHash(kind Kind, mimeType, filename string, data []byte) string {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(NormalizeMIME(mimeType)))
	h.Write([]byte{0})
	if kind == KindFile {
		h.Write([]byte(filename))
	}
	h.Write([]byte{0})
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeMIME standardizes MIME strings for cross-OS hash matching.
func NormalizeMIME(mime string) string {
	m := strings.ToLower(strings.TrimSpace(mime))
	if idx := strings.IndexByte(m, ';'); idx >= 0 {
		m = strings.TrimSpace(m[:idx])
	}
	switch m {
	case "", "text/plain", "utf8_string", "string", "text", "public.utf8-plain-text":
		return "text/plain"
	case "image/jpg", "public.jpeg":
		return "image/jpeg"
	case "public.png":
		return "image/png"
	case "com.compuserve.gif":
		return "image/gif"
	case "org.webmproject.webp":
		return "image/webp"
	default:
		return m
	}
}

// NewID generates a random 128-bit hex identifier.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Finalize fills in missing ID, Timestamp, and Hash fields.
func (c *ClipboardItem) Finalize(originID, originOS, originName string) {
	if c.ID == "" {
		c.ID = NewID()
	}
	if c.OriginID == "" {
		c.OriginID = originID
	}
	if c.OriginOS == "" {
		c.OriginOS = originOS
	}
	if c.OriginName == "" {
		c.OriginName = originName
	}
	if c.Timestamp == 0 {
		c.Timestamp = time.Now().UnixNano()
	}
	if c.Kind == KindText && c.MIMEType == "" {
		c.MIMEType = "text/plain;charset=utf-8"
	}
	c.Hash = ComputeHash(c.Kind, c.MIMEType, c.Filename, c.Data)
}

// WireHeader is the unencrypted transport header for binary clipboard packets.
// When Encrypted is true, Item fields are cleared and the inner packet is AES-256-GCM encrypted in the body.
type WireHeader struct {
	ID         string `json:"id"`
	Room       string `json:"room,omitempty"`
	OriginID   string `json:"origin_id"`
	Timestamp  int64  `json:"timestamp"`
	Encrypted  bool   `json:"encrypted"`
	Nonce      string `json:"nonce,omitempty"`
	PlainMeta  *ClipboardItem `json:"meta,omitempty"`
}

// EncodePacket encodes a ClipboardItem into the compact binary wire format:
// [4B magic "UCLP"][1B version][4B uint32 headerLen][header JSON][raw payload or ciphertext]
// If cipher is non-nil, the entire inner item (metadata + payload) is end-to-end encrypted.
func EncodePacket(item *ClipboardItem, room string, c *Cipher) ([]byte, error) {
	if item == nil {
		return nil, errors.New("nil clipboard item")
	}

	var hdr WireHeader
	hdr.ID = item.ID
	hdr.Room = room
	hdr.OriginID = item.OriginID
	hdr.Timestamp = item.Timestamp

	var body []byte
	if c != nil {
		inner, err := encodeInner(item)
		if err != nil {
			return nil, err
		}
		aad := fmt.Sprintf("%s|%s|%d", room, item.ID, item.Timestamp)
		nonce, ct, err := c.Encrypt(inner, []byte(aad))
		if err != nil {
			return nil, err
		}
		hdr.Encrypted = true
		hdr.Nonce = hex.EncodeToString(nonce)
		body = ct
	} else {
		metaCopy := *item
		metaCopy.Data = nil
		hdr.Encrypted = false
		hdr.PlainMeta = &metaCopy
		body = item.Data
	}

	hdrBytes, err := json.Marshal(hdr)
	if err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(make([]byte, 0, 4+1+4+len(hdrBytes)+len(body)))
	buf.Write(packetMagic[:])
	buf.WriteByte(packetVersion)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(hdrBytes)))
	buf.Write(lenBuf[:])
	buf.Write(hdrBytes)
	buf.Write(body)
	return buf.Bytes(), nil
}

// DecodePacket decodes a binary wire packet, decrypting if encrypted.
func DecodePacket(raw []byte, c *Cipher, maxBytes int) (*ClipboardItem, *WireHeader, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPayloadBytes
	}
	if len(raw) < 9 {
		return nil, nil, errors.New("packet too short")
	}
	if len(raw) > maxBytes+(1<<20) {
		return nil, nil, fmt.Errorf("packet exceeds max size (%d bytes)", maxBytes)
	}
	if !bytes.Equal(raw[:4], packetMagic[:]) {
		return nil, nil, errors.New("invalid packet magic")
	}
	if raw[4] != packetVersion {
		return nil, nil, fmt.Errorf("unsupported packet version %d", raw[4])
	}
	hdrLen := int(binary.BigEndian.Uint32(raw[5:9]))
	if hdrLen <= 0 || 9+hdrLen > len(raw) {
		return nil, nil, errors.New("invalid packet header length")
	}

	var hdr WireHeader
	if err := json.Unmarshal(raw[9:9+hdrLen], &hdr); err != nil {
		return nil, nil, fmt.Errorf("decode header: %w", err)
	}
	body := raw[9+hdrLen:]

	if hdr.Encrypted {
		if c == nil {
			return nil, &hdr, errors.New("encrypted packet received but no secret configured")
		}
		nonce, err := hex.DecodeString(hdr.Nonce)
		if err != nil {
			return nil, &hdr, fmt.Errorf("invalid nonce: %w", err)
		}
		aad := fmt.Sprintf("%s|%s|%d", hdr.Room, hdr.ID, hdr.Timestamp)
		plain, err := c.Decrypt(nonce, body, []byte(aad))
		if err != nil {
			return nil, &hdr, fmt.Errorf("decrypt packet: %w", err)
		}
		item, err := decodeInner(plain)
		if err != nil {
			return nil, &hdr, err
		}
		return item, &hdr, nil
	}

	if hdr.PlainMeta == nil {
		return nil, &hdr, errors.New("missing metadata in plaintext packet")
	}
	item := *hdr.PlainMeta
	item.Data = append([]byte(nil), body...)
	if item.Hash == "" {
		item.Hash = ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
	}
	return &item, &hdr, nil
}

// PeekHeader reads only the outer WireHeader without decrypting. Used by zero-knowledge relays.
func PeekHeader(raw []byte) (*WireHeader, error) {
	if len(raw) < 9 || !bytes.Equal(raw[:4], packetMagic[:]) || raw[4] != packetVersion {
		return nil, errors.New("invalid packet framing")
	}
	hdrLen := int(binary.BigEndian.Uint32(raw[5:9]))
	if hdrLen <= 0 || 9+hdrLen > len(raw) {
		return nil, errors.New("invalid packet header length")
	}
	var hdr WireHeader
	if err := json.Unmarshal(raw[9:9+hdrLen], &hdr); err != nil {
		return nil, err
	}
	return &hdr, nil
}

func encodeInner(item *ClipboardItem) ([]byte, error) {
	metaCopy := *item
	metaCopy.Data = nil
	metaBytes, err := json.Marshal(metaCopy)
	if err != nil {
		return nil, err
	}
	buf := bytes.NewBuffer(make([]byte, 0, 4+len(metaBytes)+len(item.Data)))
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(metaBytes)))
	buf.Write(lenBuf[:])
	buf.Write(metaBytes)
	buf.Write(item.Data)
	return buf.Bytes(), nil
}

func decodeInner(plain []byte) (*ClipboardItem, error) {
	if len(plain) < 4 {
		return nil, errors.New("inner payload too short")
	}
	metaLen := int(binary.BigEndian.Uint32(plain[:4]))
	if metaLen <= 0 || 4+metaLen > len(plain) {
		return nil, errors.New("invalid inner metadata length")
	}
	var item ClipboardItem
	if err := json.Unmarshal(plain[4:4+metaLen], &item); err != nil {
		return nil, fmt.Errorf("decode inner metadata: %w", err)
	}
	item.Data = append([]byte(nil), plain[4+metaLen:]...)
	if item.Hash == "" {
		item.Hash = ComputeHash(item.Kind, item.MIMEType, item.Filename, item.Data)
	}
	return &item, nil
}

// ReadLimited reads up to maxBytes+1 from r and errors if exceeded.
func ReadLimited(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPayloadBytes
	}
	lr := io.LimitReader(r, int64(maxBytes)+1)
	b, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(b) > maxBytes {
		return nil, fmt.Errorf("payload exceeds limit of %d bytes", maxBytes)
	}
	return b, nil
}

// PeerHealth is returned by GET /v1/health on peer daemons.
type PeerHealth struct {
	PID        int    `json:"pid,omitempty"` // loopback only
	DeviceID   string `json:"device_id"`
	DeviceName string `json:"device_name"`
	OS         string `json:"os"`
	Version    string `json:"version"`
	LatestID   string `json:"latest_id,omitempty"`
	LatestHash string `json:"latest_hash,omitempty"`
	LatestTS   int64  `json:"latest_ts,omitempty"`
}

// RelayNotice is sent over SSE from the relay server to connected clients.
type RelayNotice struct {
	ID         string `json:"id"`
	Room       string `json:"room"`
	OriginID   string `json:"origin_id"`
	Timestamp  int64  `json:"timestamp"`
	Size       int    `json:"size"`
	InlineB64  string `json:"inline_b64,omitempty"`
}
