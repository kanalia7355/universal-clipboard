// Package phone connects the phone bridges to the local live clipboard API.
package phone

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

const timeout = 8 * time.Second

type Client struct {
	URL    string // loopback URL including the platform path
	Origin string // ignore copies sent by this bridge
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

func (c Client) desktopCopies(ctx context.Context, scanner *bufio.Scanner, limit int, out chan<- string) {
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
		if item.Origin == c.Origin || item.Text == "" || len(item.Text) > limit {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case out <- item.Text:
		}
	}
}

func (c Client) Push(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/push", strings.NewReader(text))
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

// Subscribe returns only new copies. Cancel ctx to close the stream.
func (c Client) Subscribe(ctx context.Context, limit int) (<-chan string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/stream", nil)
	if err != nil {
		return nil, err
	}
	resp, err := daemon.Do(req)
	if err != nil {
		return nil, errors.New("could not reach the local UClip daemon")
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 6*limit+4096) // JSON can escape a single byte as \uXXXX.
	if resp.StatusCode != 200 || !scanner.Scan() || scanner.Text() != ": connected" {
		resp.Body.Close()
		return nil, errors.New("local UClip daemon did not open a live clipboard stream")
	}
	copies := make(chan string)
	go func() { defer resp.Body.Close(); c.desktopCopies(ctx, scanner, limit, copies) }()
	return copies, nil
}
