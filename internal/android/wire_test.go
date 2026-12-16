package android

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func wirePair(t *testing.T) (*direct, *direct) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	for _, c := range []net.Conn{a, b} {
		c.SetDeadline(time.Now().Add(5 * time.Second))
	}
	return newDirect(a), newDirect(b)
}

func expectPacket(t *testing.T, p *direct, cmd string) packet {
	t.Helper()
	v, err := p.receive()
	if err != nil || v.command != cmd {
		t.Fatalf("expected %s, got %s (%v)", cmd, v.command, err)
	}
	return v
}

func TestDirectApproval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	if _, err := hostKey(false); !errors.Is(err, errTrust) {
		t.Fatalf("background key creation: %v", err)
	}
	client, phone := wirePair(t)
	done := make(chan error, 1)
	go func() { done <- client.handshake(true) }()
	expectPacket(t, phone, "CNXN")
	nonce := bytes.Repeat([]byte{12}, 20)
	phone.send("AUTH", 1, 0, nonce)
	sig := expectPacket(t, phone, "AUTH")
	phone.send("AUTH", 1, 0, nonce)
	pub := expectPacket(t, phone, "AUTH")
	if sig.a != 2 || pub.a != 3 {
		t.Fatal("incorrect approval sequence")
	}
	phone.send("CNXN", 0x01000000, 4096, nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	key, err := hostKey(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA1, nonce, sig.data); err != nil {
		t.Fatal(err)
	}
	b, err := base64.StdEncoding.DecodeString(strings.Fields(string(pub.data))[0])
	if err != nil || len(b) != 524 || binary.LittleEndian.Uint32(b) != 64 || binary.LittleEndian.Uint32(b[520:]) != uint32(key.E) {
		t.Fatal("invalid Android public key")
	}
	slices.Reverse(b[8:264])
	if !bytes.Equal(b[8:264], key.N.Bytes()) {
		t.Fatal("wrong public modulus")
	}
	st, err := os.Stat(filepath.Join(home, "uclip", "android.key"))
	if err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
		t.Fatalf("private identity: %v %v", st, err)
	}
	client, phone = wirePair(t)
	go func() { done <- client.handshake(false) }()
	expectPacket(t, phone, "CNXN")
	phone.send("AUTH", 1, 0, nonce)
	expectPacket(t, phone, "AUTH")
	phone.send("AUTH", 1, 0, nonce)
	if err := <-done; !errors.Is(err, errTrust) {
		t.Fatalf("must not prompt outside setup: %v", err)
	}
}

func TestDirectReusesConnectionForLargeDuplexStream(t *testing.T) {
	client, phone := wirePair(t)
	done := make(chan error, 1)
	text := strings.Repeat("hello", 24000)
	go func() {
		err := client.handshake(false)
		if err == nil {
			var id string
			id, err = shell(t.Context(), client, "getprop ro.serialno")
			if err == nil && id != "test" {
				err = errors.New("incorrect serial")
			}
		}
		if err == nil {
			var s io.ReadWriteCloser
			s, err = client.open(t.Context(), "exec:test")
			if err == nil {
				defer s.Close()
				_, err = io.WriteString(s, text)
				if err == nil {
					var b []byte
					b, err = io.ReadAll(s)
					if err == nil && string(b) != "reply" {
						err = errors.New("lost incoming message")
					}
				}
			}
		}
		done <- err
	}()
	expectPacket(t, phone, "CNXN")
	phone.send("CNXN", 0x01000000, 1<<20, nil)
	first := expectPacket(t, phone, "OPEN")
	phone.send("OKAY", 9, first.a, nil)
	phone.send("WRTE", 9, first.a, []byte("test\nUCLIP_OK\n"))
	expectPacket(t, phone, "OKAY")
	phone.send("CLSE", 9, first.a, nil)
	second := expectPacket(t, phone, "OPEN")
	// Android 16 sometimes repeats close notifications from a query.
	phone.send("CLSE", 0, first.a, nil)
	phone.send("OKAY", 10, second.a, nil)
	phone.send("WRTE", 10, second.a, []byte("reply"))
	for len(text) > 0 {
		p := expectPacket(t, phone, "WRTE")
		if len(p.data) == 0 || len(p.data) > 4096 || !strings.HasPrefix(text, string(p.data)) {
			t.Fatal("wrong payload")
		}
		text = text[len(p.data):]
		phone.send("OKAY", 10, second.a, nil)
	}
	expectPacket(t, phone, "OKAY")
	phone.send("CLSE", 10, second.a, nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCancelDirectQuery(t *testing.T) {
	client, phone := wirePair(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := query(ctx, client, "exec:test"); done <- err }()
	expectPacket(t, phone, "OPEN")
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("query succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("query did not stop")
	}
}

func TestWiFiRestartBeforeStreamClose(t *testing.T) {
	for _, msg := range []string{"restarting in TCP mode port: 5555\n", "restarting in TCP mode port: 55", "error on port 5555"} {
		t.Run(msg, func(t *testing.T) {
			client, phone := wirePair(t)
			done := make(chan error, 1)
			go func() {
				addr, err := enableWifi(t.Context(), client)
				if err == nil && addr != "192.0.2.7:5555" {
					err = errors.New("wrong address")
				}
				done <- err
			}()
			q := expectPacket(t, phone, "OPEN")
			phone.send("OKAY", 9, q.a, nil)
			phone.send("WRTE", 9, q.a, []byte("inet 192.0.2.7/24\nUCLIP_OK\n"))
			expectPacket(t, phone, "OKAY")
			phone.send("CLSE", 9, q.a, nil)
			q = expectPacket(t, phone, "OPEN")
			phone.send("OKAY", 10, q.a, nil)
			phone.send("WRTE", 10, q.a, []byte(msg))
			phone.Close()
			if err := <-done; (err == nil) != (msg == "restarting in TCP mode port: 5555\n") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestDirectCloseAndStaleResponses(t *testing.T) {
	client, phone := wirePair(t)
	done := make(chan error, 1)
	go func() {
		err := client.handshake(false)
		if err == nil {
			var stream io.ReadWriteCloser
			stream, err = client.open(t.Context(), "exec:test")
			if err == nil {
				err = stream.Close()
			}
		}
		done <- err
	}()
	expectPacket(t, phone, "CNXN")
	phone.send("WRTE", 42, 5, []byte("old"))
	phone.send("OKAY", 42, 5, nil)
	phone.send("CLSE", 42, 5, nil)
	phone.send("CNXN", 0x01000000, 4096, nil)
	q := expectPacket(t, phone, "OPEN")
	phone.send("OKAY", 8, q.a, nil)
	closeMsg := expectPacket(t, phone, "CLSE")
	if closeMsg.a != q.a || closeMsg.b != 8 {
		t.Fatal("closed wrong stream")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBlockedCloseIsBounded(t *testing.T) {
	client, phone := wirePair(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		stream, err := client.open(t.Context(), "exec:test")
		if err == nil {
			stream.Close()
		} else {
			t.Error(err)
		}
	}()
	q := expectPacket(t, phone, "OPEN")
	phone.send("OKAY", 8, q.a, nil)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("close blocked on an unresponsive peer")
	}
}
