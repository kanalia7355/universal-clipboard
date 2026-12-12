package iphone

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/danielpaulus/go-ios/ios"
)

const changed = "com.apple.pasteboard.notify.changed"
const origin = "iPhone (CoreDevice)"

func Run(ctx context.Context, id string, wifi bool, port, limit int) error {
	// A successful mount changes the advertised services. Reopen the
	// tunnel once, including when running without a service manager.
	err := runBridge(ctx, id, wifi, port, limit, true)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return runBridge(ctx, id, wifi, port, limit, false)
	}
}

func runBridge(ctx context.Context, id string, wifi bool, port, limit int, allowMount bool) error {
	var proxy net.Conn
	var device ios.DeviceEntry
	for waiting := false; ; waiting = true {
		device, _ = usbPhone(usbDevices(ctx), id)
		if device.Properties.SerialNumber != "" {
			service, err := ios.ConnectToService(device, proxyName)
			if err != nil {
				return errors.New("could not open CoreDevice over USB. Unlock the paired iPhone and check Developer Mode")
			}
			proxy = service.Conn()
			log.Print("Connected via USB.")
			break
		}
		if wifi {
			if c, err := wireless(ctx, id); err == nil {
				proxy = c
				log.Print("Connected via Wi-Fi.")
				break
			}
		}
		if !waiting {
			log.Print("Waiting for the paired iPhone.")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	defer proxy.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tun, err := openTunnel(ctx, proxy)
	if err != nil {
		return errors.New("could not open the CoreDevice tunnel")
	}
	ports, err := tun.services(ctx, id)
	if err != nil {
		return errors.New("could not verify services on the paired iPhone")
	}
	if ports.board == 0 {
		if !allowMount {
			return errors.New("pasteboard service unavailable after mounting the Developer Disk Image")
		}
		if ports.image == 0 {
			return errors.New("iPhone image service unavailable. Check Developer Mode")
		}
		return tun.mountImage(ctx, ports)
	}
	if ports.notifications == 0 {
		return errors.New("iPhone notification service unavailable")
	}
	notifications, err := tun.dial(ctx, ports.notifications)
	if err != nil {
		return errors.New("could not connect to iPhone notifications")
	}
	defer notifications.Close()
	notes := ios.NewPlistCodecReadWriter(notifications, notifications)
	if ios.RsdCheckin(notifications) != nil || notes.Write(dict{"Command": "ObserveNotification", "Name": changed}) != nil {
		return errors.New("could not subscribe to iPhone notifications")
	}
	notifications.SetDeadline(time.Time{})
	conn, err := tun.dial(ctx, ports.board)
	if err != nil {
		return errors.New("could not connect to the iPhone pasteboard")
	}
	defer conn.Close()
	client, err := connectXPC(conn, 3)
	if err != nil {
		return errors.New("could not start the pasteboard service")
	}
	events := make(chan struct{}, 1)
	go watchPhone(ctx, notes, events)
	return syncText(ctx, boardClient(conn, client), events, fmt.Sprintf("http://127.0.0.1:%d", port), limit)
}

func watchPhone(ctx context.Context, notes ios.PlistCodecReadWriter, events chan<- struct{}) {
	defer close(events)
	for ctx.Err() == nil {
		var note struct{ Command, Name string }
		if notes.Read(&note) != nil || note.Command == "ProxyDeath" {
			return
		}
		if note.Name == changed {
			// Changes coalesce on the general pasteboard.
			select {
			case events <- struct{}{}:
			default:
			}
		}
	}
}

// The live stream sends a keepalive every 25 seconds. Bound individual
// reads so a stalled daemon cannot leave the bridge subscribed forever.
type daemonConn struct{ net.Conn }

func (c daemonConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(45 * time.Second))
	return c.Conn.Read(p)
}

var daemon = &http.Client{
	Transport: &http.Transport{
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return daemonConn{conn}, nil
		},
	},

	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func desktopCopies(ctx context.Context, scanner *bufio.Scanner, limit int, out chan<- string) {
	defer close(out)
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var item struct{ Origin, Text string }
		if json.Unmarshal([]byte(line), &item) != nil {
			return
		}
		if item.Origin == origin || item.Text == "" || len(item.Text) > limit {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case out <- item.Text:
		}
	}
}

func push(ctx context.Context, url, text string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/ios/push", strings.NewReader(text))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain;charset=utf-8")
	resp, err := daemon.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("UClip rejected phone copy")
	}
	return nil
}

// A single loop owns the board. Even if a notification arrives during SET,
// its revision is recorded before the next PULL can run.
func syncText(ctx context.Context, request requestFunc, events <-chan struct{}, url string, limit int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	initial, err := request(pull("allPromised"))
	if err != nil {
		return errors.New("could not read the iPhone pasteboard revision")
	}
	seen := initial.revision
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/v1/ios/stream", nil)
	if err != nil {
		return err
	}
	resp, err := daemon.Do(req)
	if err != nil {
		return errors.New("could not reach the local UClip daemon")
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 6*limit+4096) // JSON can escape a single byte as \uXXXX.
	if resp.StatusCode != 200 || !scanner.Scan() || scanner.Text() != ": connected" {
		return errors.New("local UClip daemon did not open a live clipboard stream")
	}
	copies := make(chan string)
	go desktopCopies(ctx, scanner, limit, copies)
	log.Print("Ready for native text copy and paste.")
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text, ok := <-copies:
			if !ok {
				return errors.New("UClip stream closed")
			}
			result, err := request(setText(text))
			if err != nil {
				return errors.New("could not write the iPhone pasteboard")
			}
			seen = result.revision
			continue
		case _, ok := <-events:
			if !ok {
				return errors.New("iPhone notifications stopped")
			}
		case <-ticker.C: // Also detect a silently broken Wi-Fi connection.
		}
		info, err := request(pull("allPromised"))
		if err != nil {
			return errors.New("could not check the iPhone pasteboard")
		}
		if info.revision == seen {
			continue
		}
		seen = info.revision
		if !info.offersText() {
			continue
		}
		// Resolving secondary rich representations can stall Notes for a minute.
		data, err := request(pull("promiseSecondary"))
		if err != nil {
			return errors.New("could not read the iPhone pasteboard")
		}
		seen = data.revision
		if text := data.text(); text != "" && len(text) <= limit {
			if push(ctx, url, text) != nil {
				return errors.New("could not send phone copy to the local UClip daemon")
			}
		}
	}
}
