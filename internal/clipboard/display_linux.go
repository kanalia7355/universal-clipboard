package clipboard

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"
	"golang.design/x/x11"
)

// Retain the socket so cancellation can interrupt an outstanding X reply.
// xgb's graceful Close itself needs a round trip to the display.
func dialX11(ctx context.Context) (net.Conn, *xgb.Conn, error) {
	display := os.Getenv("DISPLAY")
	i := strings.LastIndexByte(display, ':')
	if i < 0 {
		return nil, nil, errors.New("invalid or empty DISPLAY")
	}
	host, number := display[:i], display[i+1:]
	number, screen, _ := strings.Cut(number, ".")
	num, err := strconv.ParseUint(number, 10, 16)
	if err != nil {
		return nil, nil, err
	}
	network, address := "unix", "/tmp/.X11-unix/X"+number
	if strings.HasPrefix(host, "/") {
		address = host + ":" + number
		host = ""
	} else {
		host = strings.TrimPrefix(host, "tcp/")
		host = strings.TrimPrefix(host, "unix/")
		if host != "" && host != "unix" {
			network, address = "tcp", net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(6000+int(num)))
		}
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	c, err := xgb.NewConnNetWithCookieHex(raw, displayCookie(host, number))
	if err != nil {
		raw.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	c.DisplayNumber = int(num)
	if screen != "" {
		n, e := strconv.Atoi(screen)
		if e != nil || n < 0 || n >= len(x.Setup(c).Roots) {
			raw.Close()
			return nil, nil, errors.New("invalid X11 screen")
		}
		c.DefaultScreen = n
	}
	return raw, c, nil
}

// NewConnNet has no DISPLAY metadata for Xauthority matching. Use the
// same local host, display number and wildcard rules as xgb.NewConn.
func displayCookie(host, number string) string {
	if host == "" || host == "unix" || host == "localhost" {
		host, _ = os.Hostname()
	}
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		path = filepath.Join(os.Getenv("HOME"), ".Xauthority")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	entries, err := x11.ParseXauthority(raw)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.Name != x11.MITCookie || (e.Number != "" && e.Number != number) {
			continue
		}
		if e.Family == x11.FamilyWild || (e.Family == x11.FamilyLocal && e.Address == host) {
			return hex.EncodeToString(e.Data)
		}
	}
	return ""
}
