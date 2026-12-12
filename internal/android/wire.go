package android

// The phone-side ADB protocol is documented in AOSP's docs/dev/protocol.md.
// UClip needs one stream at a time: the setup queries finish before the
// long-lived clipboard exchange begins. There is no local adb listener.

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"
)

const maxPacket = 64 << 10
const writeChunk = 4096

type packet struct {
	command string
	a, b    uint32
	data    []byte
}

type direct struct {
	io.ReadWriteCloser
	sendMu sync.Mutex // keep each header and body together on USB
	next   uint32
}

func newDirect(conn io.ReadWriteCloser) *direct {
	return &direct{ReadWriteCloser: conn}
}

func (d *direct) send(cmd string, a, b uint32, data []byte) error {
	var hdr [24]byte
	copy(hdr[:], cmd)
	le := binary.LittleEndian
	le.PutUint32(hdr[4:], a)
	le.PutUint32(hdr[8:], b)
	le.PutUint32(hdr[12:], uint32(len(data)))
	le.PutUint32(hdr[16:], checksum(data))
	le.PutUint32(hdr[20:], ^le.Uint32(hdr[:]))
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	if _, err := d.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) > 0 {
		_, err := d.Write(data)
		return err
	}
	return nil
}

func checksum(data []byte) (sum uint32) {
	for _, b := range data {
		sum += uint32(b)
	}
	return sum
}

// Read exactly one header, then exactly the advertised payload. A larger
// buffered USB read could wait for a short packet while the phone awaits ACK.
func (d *direct) receive() (packet, error) {
	var hdr [24]byte
	if _, err := io.ReadFull(d, hdr[:]); err != nil {
		return packet{}, err
	}
	le := binary.LittleEndian
	n := le.Uint32(hdr[12:])
	if n > maxPacket || le.Uint32(hdr[20:]) != ^le.Uint32(hdr[:]) {
		return packet{}, errors.New("invalid adb packet")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(d, data); err != nil {
		return packet{}, err
	}
	if checksum(data) != le.Uint32(hdr[16:]) {
		return packet{}, errors.New("invalid adb checksum")
	}
	return packet{string(hdr[:4]), le.Uint32(hdr[4:]), le.Uint32(hdr[8:]), data}, nil
}

// A previous USB session may have closed while adbd was still sending.
// Never route a leftover stream packet into a new session.
func (d *direct) greeting() (packet, error) {
	for range 16 {
		p, err := d.receive()
		if err != nil {
			return packet{}, err
		}
		switch p.command {
		case "WRTE", "OKAY", "CLSE":
			continue
		default:
			return p, nil
		}
	}
	return packet{}, errors.New("too many stale adb packets")
}

// Negotiate the original checksummed protocol without delayed ACKs.
func (d *direct) handshake(pair bool) error {
	if err := d.send("CNXN", 0x01000000, maxPacket, []byte("host::\x00")); err != nil {
		return err
	}
	p, err := d.greeting()
	if err != nil {
		return err
	}
	if p.command == "AUTH" {
		p, err = d.authorize(p, pair)
		if err != nil {
			return err
		}
	}
	if p.command != "CNXN" || p.b < 4096 {
		return errors.New("phone rejected the adb connection")
	}
	return nil
}

// Short-lived commands can close while their last acknowledgment is
// in flight. adbd may repeat CLSE for the already-finished stream.
func (d *direct) receiveFor(local uint32) (packet, error) {
	for {
		p, err := d.receive()
		if err != nil || p.command != "CLSE" || p.b >= local {
			return p, err
		}
	}
}

func (d *direct) open(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	stop := context.AfterFunc(ctx, func() { d.Close() })
	defer stop()
	d.next++
	if err := d.send("OPEN", d.next, 0, []byte(service+"\x00")); err != nil {
		return nil, err
	}
	p, err := d.receiveFor(d.next)
	if err != nil {
		return nil, err
	}
	if p.command != "OKAY" || p.b != d.next || p.a == 0 {
		return nil, errors.New("phone refused adb service")
	}
	s := &stream{d: d, local: d.next, remote: p.a, ack: make(chan struct{}, 1), in: make(chan []byte, 1), done: make(chan struct{})}
	go s.pump()
	return s, nil
}

// A single reader routes write acknowledgments independently of clipboard
// data. Acknowledge inbound packets only as the application consumes them.
type stream struct {
	d             *direct
	local, remote uint32
	ack           chan struct{}
	in            chan []byte
	done          chan struct{}
	tail          []byte
	readErr       error
	closeOnce     sync.Once
	err           error // published by closing done
}

func (s *stream) pump() {
	defer close(s.done)
	defer close(s.in)
	for {
		p, err := s.d.receiveFor(s.local)
		if err != nil {
			s.err = err
			return
		}
		if p.b != s.local || p.a != s.remote && p.command != "CLSE" {
			s.err = errors.New("wrong adb stream")
			return
		}
		switch p.command {
		case "CLSE":
			return
		case "OKAY":
			select {
			case s.ack <- struct{}{}:
			default:
				// adbd can signal writability more than once.
			}
		case "WRTE":
			select {
			case s.in <- p.data:
			default:
				s.err = errors.New("adb window exceeded")
				return
			}
		default:
			s.err = errors.New("unexpected adb stream packet")
			return
		}
	}
}

func (s *stream) Read(buf []byte) (int, error) {
	for len(s.tail) == 0 {
		if s.readErr != nil {
			return 0, s.readErr
		}
		b, ok := <-s.in
		if !ok {
			<-s.done
			if s.err != nil {
				return 0, s.err
			}
			return 0, io.EOF
		}
		// Deliver bytes already received even if adbd restarts during ACK.
		s.readErr = s.d.send("OKAY", s.local, s.remote, nil)
		s.tail = b
	}
	n := copy(buf, s.tail)
	s.tail = s.tail[n:]
	return n, nil
}

func (s *stream) Write(b []byte) (int, error) {
	n := 0
	for len(b) > 0 {
		// Keep writes within Android shell pipe atomic-write limits.
		size := min(len(b), writeChunk)
		// An extra idle readiness notification cannot acknowledge this write.
		select {
		case <-s.ack:
		default:
		}
		if err := s.d.send("WRTE", s.local, s.remote, b[:size]); err != nil {
			return n, err
		}
		select {
		case <-s.ack:
			n += size
			b = b[size:]
		case <-s.done:
			return n, io.ErrClosedPipe
		}
	}
	return n, nil
}

func (s *stream) Close() error {
	// A fully drained query leaves the transport reusable.
	select {
	case <-s.done:
		return s.err
	default:
	}
	// USB stays connected after closing the host descriptor. Tell adbd to
	// stop the helper, but never wait indefinitely on a blocked writer.
	s.closeOnce.Do(func() {
		force := time.AfterFunc(250*time.Millisecond, func() { s.d.Close() })
		_ = s.d.send("CLSE", s.local, s.remote, nil)
		force.Stop()
		s.d.Close()
	})
	return nil
}
