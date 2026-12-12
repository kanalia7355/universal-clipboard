package android

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/narasaka/universal-clipboard/internal/phone"
)

// server is the on-phone clipboard helper. Its source is in server/;
// rebuild it with make android-server.
//
//go:embed uclip-server.dex
var server []byte

const (
	// Leave room for UTF-16 and metadata in Android Binder transactions.
	maxTextBytes = 256 << 10
	serverMain   = "dev.uclip.Server"
	serverPath   = "/data/local/tmp/uclip-server.dex"
	origin       = "Android (ADB)"
)

var (
	errNoClipboardAPI = errors.New("Android clipboard API unavailable on this device")
	errAccessDenied   = errors.New("Android denied clipboard access")
)

// Run waits for the paired phone, then syncs text with the local UClip
// daemon on port until the connection drops. Callers restart it.
func Run(ctx context.Context, p Pairing, port, limit int) error {
	f := finder{pairing: p}
	const poll = 3 * time.Second
	var backoff time.Duration
	var resetAfter time.Time
	waiting := false
	for {
		transport, link, err := f.find(ctx)
		if transport != "" {
			var ready bool
			ready, err = session(ctx, transport, p.Serial, link, fmt.Sprintf("http://127.0.0.1:%d", port), limit)
			if ready {
				// Established sessions reconnect promptly after a disconnect.
				return err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay := poll
		if err != nil || f.restarted {
			// Keep polling a healthy server every three seconds. Forget
			// previous failures only after a full minute without another
			// restart, excluding the time spent waiting to retry.
			if time.Now().Before(resetAfter) {
				delay = backoff
			}
			if errors.Is(err, errNoClipboardAPI) || errors.Is(err, errAccessDenied) {
				delay = time.Minute
			}
			backoff = min(2*delay, time.Minute)
			resetAfter = time.Now().Add(delay + time.Minute)
			if err != nil {
				log.Printf("android: %v, retrying in %s", err, delay)
			} else {
				log.Printf("android: started shared adb server, checking for phone in %s", delay)
			}
			waiting = false
		} else if !waiting {
			log.Print("android: waiting for the paired phone")
			waiting = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

type finder struct {
	pairing     Pairing
	lastConnect time.Time
	restarted   bool
}

// find returns the adb transport of the paired phone, preferring USB.
func (f *finder) find(ctx context.Context) (string, string, error) {
	list, restarted, err := devices(ctx)
	f.restarted = restarted
	if err != nil {
		return "", "", err
	}
	var wifi string
	offlineSaved := false
	for _, d := range list {
		if d.state == "offline" && d.transport == f.pairing.Address {
			offlineSaved = true
		}
		if d.state != "device" {
			continue
		}
		// A transport can disappear and be reused by a different device.
		serial, err := shell(ctx, d.transport, "getprop ro.serialno")
		if err != nil || serial == "" || serial != f.pairing.Serial {
			continue
		}
		if !d.network() {
			return d.transport, "USB", nil
		}
		wifi = d.transport
	}
	if wifi != "" {
		return wifi, "Wi-Fi", nil
	}
	// Android 11+ wireless debugging reconnects through adb's mDNS on its own.
	// For adb tcpip, reconnect to the saved address at most every 15 seconds.
	if f.pairing.Address != "" && time.Since(f.lastConnect) > 15*time.Second {
		f.lastConnect = time.Now()
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if offlineSaved {
			_, _ = adb(cctx, "disconnect", f.pairing.Address)
		}
		_, _ = adb(cctx, "connect", f.pairing.Address)
		cancel()
	}
	return "", "", nil
}

// session copies the helper to the phone, runs it as the adb shell user
// and syncs until either side stops.
func session(ctx context.Context, transport, serial, link, url string, limit int) (ready bool, err error) {
	helperLimit := min(limit, maxTextBytes)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A network address can change owners after discovery. Check inside
	// each remote shell before copying or running anything on that device.
	quoted := "'" + strings.ReplaceAll(serial, "'", "'\\''") + "'"
	guard := `[ "$(getprop ro.serialno)" = ` + quoted + " ] && "

	// Replace the file by rename: a helper still running from a dropped
	// connection keeps its old copy mapped and would crash on an overwrite.
	pushCtx, stopPush := context.WithTimeout(ctx, 15*time.Second)
	defer stopPush()
	install := fmt.Sprintf("rm -f %[1]s.tmp && cat > %[1]s.tmp && chmod 444 %[1]s.tmp && mv -f %[1]s.tmp %[1]s", serverPath)
	push := adbCommand(pushCtx, "-s", transport, "shell", "-T", guard+install)
	push.Stdin = bytes.NewReader(server)
	if err := push.Run(); err != nil {
		return false, fmt.Errorf("copy helper to phone: %w", err)
	}
	if xiaomi(ctx, transport) {
		if mode, _ := shell(ctx, transport, guard+"appops get com.android.shell "+xiaomiClipboardOp); !strings.Contains(mode, "allow") {
			log.Print("android: this Xiaomi phone hides its copies from adb, so only computer-to-phone sync works. Rerun uclip setup --android to allow it")
		}
	}

	cmd := adbCommand(ctx, "-s", transport, "shell", "-T",
		guard+fmt.Sprintf("getprop ro.serialno && CLASSPATH=%s app_process / %s %d", serverPath, serverMain, helperLimit))
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		// Base64 grows text by a third; allow the payload limit plus headroom.
		sc.Buffer(make([]byte, 64<<10), helperLimit*4/3+1024)
		for sc.Scan() {
			select {
			case lines <- strings.TrimRight(sc.Text(), "\r"):
			case <-ctx.Done():
				return
			}
		}
	}()

	// Check identity again on the exact adb stream used for clipboard data.
	// An IP can be reassigned between discovery and launching the helper.
	if err := awaitHelper(ctx, lines, serial); err != nil {
		return false, err
	}
	send := func(line string) error {
		// A stalled adb pipe must not prevent heartbeat checks forever.
		timer := time.AfterFunc(15*time.Second, cancel)
		defer timer.Stop()
		_, err := io.WriteString(stdin, line+"\n")
		return err
	}
	return true, syncText(ctx, send, lines, url, limit, link)
}

func awaitHelper(ctx context.Context, lines <-chan string, serial string) error {
	startup := time.NewTimer(20 * time.Second)
	defer startup.Stop()
	verified := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-startup.C:
			return errors.New("phone helper did not start")
		case line, ok := <-lines:
			if !ok {
				return errors.New("phone helper exited during startup")
			}
			if !verified {
				if line != serial {
					return errors.New("phone identity changed during startup")
				}
				verified = true
				continue
			}
			// app_process can print diagnostics before it calls main. Never
			// include raw stdout or clipboard frames in error messages.
			switch line {
			case "READY":
				return nil
			case "ERR NoSuchMethodException", "ERR ClassNotFoundException":
				return errNoClipboardAPI
			case "ERR SecurityException":
				return errAccessDenied
			}
			if strings.HasPrefix(line, "ERR ") || strings.HasPrefix(line, "CLIP ") {
				return errors.New("phone helper failed during startup")
			}
		}
	}
}

// syncText relays between the helper and the daemon. send writes one line
// to the helper; lines carries the helper's output.
func syncText(ctx context.Context, send func(string) error, lines <-chan string, url string, limit int, link string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := phone.Client{URL: url + "/v1/android", Origin: origin}
	copies, err := client.Subscribe(ctx, limit)
	if err != nil {
		return err
	}
	log.Printf("android: connected via %s, ready for copy and paste", link)

	// A Wi-Fi link can drop silently. Ping the helper and expect PONG.
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	var pending time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text, ok := <-copies:
			if !ok {
				return errors.New("UClip stream closed")
			}
			if len(text) > maxTextBytes {
				continue
			}
			if err := send("SET " + base64.StdEncoding.EncodeToString([]byte(text))); err != nil {
				return fmt.Errorf("write to phone: %w", err)
			}
		case <-ping.C:
			if !pending.IsZero() && time.Since(pending) > 15*time.Second {
				return errors.New("phone stopped responding")
			}
			if pending.IsZero() {
				pending = time.Now()
			}
			if err := send("PING"); err != nil {
				return fmt.Errorf("write to phone: %w", err)
			}
		case line, ok := <-lines:
			if !ok {
				return errors.New("phone disconnected")
			}
			switch {
			case line == "PONG":
				pending = time.Time{}
			case strings.HasPrefix(line, "CLIP "):
				text, err := base64.StdEncoding.DecodeString(line[5:])
				if err != nil || len(text) == 0 || len(text) > min(limit, maxTextBytes) {
					continue
				}
				if client.Push(ctx, string(text)) != nil {
					return errors.New("could not send phone copy to the local UClip daemon")
				}
			case strings.HasPrefix(line, "ERR write "):
				log.Print("android: phone rejected clipboard write")
			case strings.HasPrefix(line, "ERR read "):
				log.Print("android: phone helper could not read the clipboard")
			}
		}
	}
}
