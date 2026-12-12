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
	return &usbConn{usbInterface: u, file: f, done: make(chan struct{})}, nil
}

func (c *usbConn) Close() error {
	c.once.Do(func() { close(c.done); c.file.Close() })
	return nil
}

type bulkTransfer struct {
	endpoint, length, timeout uint32
	data                      *byte
}

func (c *usbConn) bulk(endpoint uint32, data []byte) (int, error) {
	// USBDEVFS_BULK = _IOWR('U',2,struct usbdevfs_bulktransfer).
	const request = 0xc0005502 | unsafe.Sizeof(bulkTransfer{})<<16
	// Stay within the daemon's three-second cancellation budget, but
	// allow a multi-packet transfer longer than an idle header poll.
	timeout := uint32(1000)
	if len(data) > c.packetSize {
		timeout = 2500
	}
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

func (c *usbConn) Read(b []byte) (int, error) {
	for {
		select {
		case <-c.done:
			return 0, io.ErrClosedPipe
		default:
		}
		n, err := c.bulk(c.in, b)
		// A timeout after multiple packets may have consumed part of
		// the payload. Reconnect instead of retrying a misaligned read.
		if err == unix.ETIMEDOUT && len(b) <= c.packetSize || err == nil && n == 0 {
			continue
		}
		return n, err
	}
}

func (c *usbConn) Write(b []byte) (int, error) {
	n, err := c.bulk(c.out, b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err == nil && n > 0 && n%c.packetSize == 0 {
		_, err = c.bulk(c.out, nil)
	}
	return n, err
}
