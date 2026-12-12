package android

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Select only the Android debugging interface, without opening any other
// functions on the phone or detaching a kernel driver. See usbdevice_fs.h.
type usbInterface struct {
	path       string
	number     uint32
	in, out    uint32
	packetSize int
}

func usbDevices(root string) []device {
	var list []device
	dirs, _ := filepath.Glob(filepath.Join(root, "*:*"))
	for _, dir := range dirs {
		attr := func(path string) string {
			data, _ := os.ReadFile(filepath.Join(dir, path))
			return strings.TrimSpace(string(data))
		}
		if attr("bInterfaceClass") != "ff" || attr("bInterfaceSubClass") != "42" || attr("bInterfaceProtocol") != "01" {
			continue
		}
		// Read relative to the real interface, not the /sys/bus symlink.
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		dir = real
		bus, e1 := strconv.Atoi(attr("../busnum"))
		addr, e2 := strconv.Atoi(attr("../devnum"))
		id, e3 := strconv.ParseUint(attr("bInterfaceNumber"), 16, 8)
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		u := &usbInterface{path: fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, addr), number: uint32(id)}
		eps, _ := filepath.Glob(filepath.Join(dir, "ep_*"))
		for _, ep := range eps {
			if attr(filepath.Base(ep)+"/type") != "Bulk" {
				continue
			}
			n, err := strconv.ParseUint(attr(filepath.Base(ep)+"/bEndpointAddress"), 16, 8)
			if err != nil {
				continue
			}
			if n&128 != 0 {
				u.in = uint32(n)
			} else {
				u.out = uint32(n)
				size, _ := strconv.ParseUint(attr(filepath.Base(ep)+"/wMaxPacketSize"), 16, 16)
				u.packetSize = int(size)
			}
		}
		if u.in == 0 || u.out == 0 || u.packetSize == 0 {
			continue
		}
		state := "device"
		if unix.Access(u.path, unix.R_OK|unix.W_OK) == unix.EACCES {
			state = "no permissions"
		}
		list = append(list, device{transport: attr("../serial"), state: state, usb: u})
	}
	return list
}

type usbConn struct {
	*usbInterface
	file *os.File
	bulk func(uint32, []byte, uint32) (int, error)
	done chan struct{}
	once sync.Once
}

func (u *usbInterface) open() (*usbConn, error) {
	f, err := os.OpenFile(u.path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	const claim = 0x8004550f // _IOR('U',15,unsigned int)
	if err := unix.IoctlSetPointerInt(int(f.Fd()), claim, int(u.number)); err != nil {
		f.Close()
		if errors.Is(err, unix.EBUSY) {
			return nil, errors.New("Android USB interface already in use. Stop UClip before pairing again or use --reuse")
		}
		return nil, err
	}
	c := &usbConn{usbInterface: u, file: f, done: make(chan struct{})}
	c.bulk = c.ioctl
	// A host process exiting does not unplug the cable. Discard old
	// responses before sending CNXN, including any pending AUTH token.
	if err := c.drain(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *usbConn) Close() error {
	c.once.Do(func() { close(c.done); c.file.Close() })
	return nil
}

type bulkTransfer struct {
	endpoint, length, timeout uint32
	data                      *byte
}

func (c *usbConn) drain() error {
	buf := make([]byte, maxBulk)
	for range 32 {
		_, err := c.bulk(c.in, buf, 25)
		if err == unix.ETIMEDOUT {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return errors.New("Android USB endpoint did not become idle")
}

func (c *usbConn) transfer(endpoint uint32, data []byte) (int, error) {
	// Stay within the daemon's three-second cancellation budget, but
	// allow a multi-packet transfer longer than an idle header poll.
	timeout := uint32(1000)
	if len(data) > c.packetSize {
		timeout = 2500
	}
	return c.bulk(endpoint, data, timeout)
}

func (c *usbConn) ioctl(endpoint uint32, data []byte, timeout uint32) (int, error) {
	// USBDEVFS_BULK = _IOWR('U',2,struct usbdevfs_bulktransfer).
	const request = 0xc0005502 | unsafe.Sizeof(bulkTransfer{})<<16
	t := bulkTransfer{endpoint, uint32(len(data)), timeout, unsafe.SliceData(data)}
	raw, err := c.file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n uintptr
	var errno syscall.Errno
	err = raw.Control(func(fd uintptr) { n, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, request, uintptr(unsafe.Pointer(&t))) })
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

// Keep individual usbfs operations within 16 KiB, a multiple of the
// bulk endpoint packet size. The ADB frame can span several operations.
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
		// A timeout after multiple packets may have consumed part of
		// the payload. Reconnect instead of retrying a misaligned read.
		if err == unix.ETIMEDOUT && len(b) <= c.packetSize || err == nil && n == 0 {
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
	// A zero-length packet ends the complete transfer, never an inner chunk.
	if total > 0 && total%c.packetSize == 0 {
		_, err := c.transfer(c.out, nil)
		return total, err
	}
	return total, nil
}
