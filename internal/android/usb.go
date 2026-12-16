//go:build linux || windows

package android

import (
	"errors"
	"io"
)

func (c *usbConn) drain() error {
	buf := make([]byte, maxBulk)
	for range 32 {
		_, err := c.bulk(c.in, buf, 25)
		if err == errTimeout {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return errors.New("Android USB endpoint did not become idle")
}

func (c *usbConn) transfer(endpoint uint32, data []byte) (int, error) {
	timeout := uint32(1000)
	if len(data) > c.packetSize {
		timeout = 2500
	}
	return c.bulk(endpoint, data, timeout)
}

const maxBulk = 16 << 10

func (c *usbConn) Read(b []byte) (int, error) {
	b = b[:min(len(b), maxBulk)]
	for {
		select {
		case <-c.done:
			return 0, io.ErrClosedPipe
		default:
		}
		n, err := c.transfer(c.in, b)
		if err == errTimeout && len(b) <= c.packetSize || err == nil && n == 0 {
			continue
		}
		return n, err
	}
}

func (c *usbConn) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), maxBulk)]
		n, err := c.transfer(c.out, chunk)
		total += n
		if err != nil {
			return total, err
		}
		if n != len(chunk) {
			return total, io.ErrShortWrite
		}
		b = b[n:]
	}
	if total > 0 && total%c.packetSize == 0 {
		_, err := c.transfer(c.out, nil)
		return total, err
	}
	return total, nil
}
