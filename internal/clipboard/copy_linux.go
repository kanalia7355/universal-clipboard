package clipboard

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

// The process owning the desktop selection must outlive "uclip copy".
// Use the running daemon as owner, with no public HTTP write endpoint.
func copySocket() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return ""
	}
	return filepath.Join(dir, "uclip-copy.sock")
}

func (b *linuxBackend) serveCopy(ctx context.Context) {
	path := copySocket()
	if path == "" {
		return
	}
	addr := &net.UnixAddr{Name: path, Net: "unix"}
	l, err := net.ListenUnix("unix", addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		// A hard shutdown can leave a stale socket in the private runtime dir.
		c, e := net.DialTimeout("unix", path, time.Second)
		if e == nil {
			c.Close()
			return
		}
		if info, e2 := os.Lstat(path); !errors.Is(e, syscall.ECONNREFUSED) || e2 != nil || info.Mode()&os.ModeSocket == 0 {
			return
		}
		if os.Remove(path) != nil {
			return
		}
		l, err = net.ListenUnix("unix", addr)
	}
	if err != nil {
		return
	}
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		data, err := protocol.ReadLimited(conn, b.opts.MaxBytes)
		if err == nil && len(data) > 0 && b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: data}) == nil {
			conn.Write([]byte("OK"))
		}
		conn.Close()
	}
}

// CopyText also works without a daemon if a standalone clipboard utility
// is installed. Only this short-lived CLI command uses that fallback.
func CopyText(ctx context.Context, data []byte) error {
	if path := copySocket(); path != "" && len(data) > 0 {
		c, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := c.Write(data); err != nil {
				return err
			}
			if err := c.(*net.UnixConn).CloseWrite(); err != nil {
				return err
			}
			resp, err := protocol.ReadLimited(c, 2)
			if err != nil {
				return err
			}
			if string(resp) != "OK" {
				return errors.New("daemon could not set clipboard")
			}
			return nil
		}
	}
	cmd := exec.CommandContext(ctx, "wl-copy", "--type", "text/plain;charset=utf-8")
	if os.Getenv("WAYLAND_DISPLAY") == "" || cmd.Err != nil {
		cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "UTF8_STRING", "-i")
	}
	if cmd.Err != nil {
		return errors.New("start uclip first, or install wl-clipboard or xclip for standalone copy")
	}
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Run()
}
