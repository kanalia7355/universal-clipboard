package clipboard

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// A Wayland session may only support clipboard access through XWayland.
// Inspect wl_registry before choosing the backend so the X11 fallback
// always uses the same incremental reader, writer and poll interval.
func hasDataControl() bool {
	path := os.Getenv("WAYLAND_DISPLAY")
	if path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), path)
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	// wl_display.get_registry(new_id=2), then wl_display.sync(new_id=3).
	order := binary.NativeEndian
	if err := binary.Write(c, order, [6]uint32{1, 12<<16 | 1, 2, 1, 12 << 16, 3}); err != nil {
		return false
	}
	for {
		var h [2]uint32
		if binary.Read(c, order, &h) != nil || h[0] == 3 {
			return false
		}
		size := int(h[1]>>16) - 8
		if size < 0 {
			return false
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(c, body); err != nil {
			return false
		}
		if h[0] != 2 || uint16(h[1]) != 0 || len(body) < 12 {
			continue
		}
		// wl_registry.global(name, interface, version)
		n := int(order.Uint32(body[4:]))
		if n < 1 || n > size-8 {
			continue
		}
		switch string(body[8 : 8+n-1]) {
		case "ext_data_control_manager_v1", "zwlr_data_control_manager_v1":
			return true
		}
	}
}
