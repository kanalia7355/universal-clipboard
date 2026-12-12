package protocol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
)

// Cipher provides AES-256-GCM end-to-end encryption and room authentication tokens
// derived from a shared user secret using RFC 5869 HKDF-SHA256.
type Cipher struct {
	aead      cipher.AEAD
	authToken string
	roomID    string
}

// NewCipher derives independent encryption, auth-token, and room-id keys from secret.
func NewCipher(secret, room string) (*Cipher, error) {
	if secret == "" {
		return nil, nil
	}
	if room == "" {
		room = "default"
	}
	prk := hkdfExtract([]byte("uclip-v1-salt:"+room), []byte(secret))
	encKey := hkdfExpand(prk, []byte("uclip-v1-aead-key"), 32)
	authKey := hkdfExpand(prk, []byte("uclip-v1-auth-token"), 32)
	roomKey := hkdfExpand(prk, []byte("uclip-v1-room-id"), 16)

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{
		aead:      aead,
		authToken: hex.EncodeToString(authKey),
		roomID:    hex.EncodeToString(roomKey),
	}, nil
}

// AuthToken returns the bearer token derived from the secret (never the raw secret).
func (c *Cipher) AuthToken() string {
	if c == nil {
		return ""
	}
	return c.authToken
}

// RoomID returns an opaque room identifier derived from the secret and room name.
func (c *Cipher) RoomID() string {
	if c == nil {
		return "default"
	}
	return c.roomID
}

// VerifyToken checks a bearer token in constant time.
func (c *Cipher) VerifyToken(candidate string) bool {
	if c == nil || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.authToken), []byte(candidate)) == 1
}

// Encrypt encrypts plaintext with AES-256-GCM using a fresh random 96-bit nonce.
func (c *Cipher) Encrypt(plaintext, aad []byte) (nonce, ciphertext []byte, err error) {
	if c == nil {
		return nil, nil, errors.New("cipher is nil")
	}
	nonce = make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	ciphertext = c.aead.Seal(nil, nonce, plaintext, aad)
	return nonce, ciphertext, nil
}

// Decrypt decrypts ciphertext with AES-256-GCM.
func (c *Cipher) Decrypt(nonce, ciphertext, aad []byte) ([]byte, error) {
	if c == nil {
		return nil, errors.New("cipher is nil")
	}
	if len(nonce) != c.aead.NonceSize() {
		return nil, errors.New("invalid nonce size")
	}
	return c.aead.Open(nil, nonce, ciphertext, aad)
}

// GenerateSecret returns a random 256-bit hex secret suitable for E2EE sync.
func GenerateSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func hkdfExtract(salt, ikm []byte) []byte {
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

func hkdfExpand(prk, info []byte, length int) []byte {
	out := make([]byte, 0, length)
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}
