package android

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type device struct {
	transport string // what adb -s takes: USB serial, ip:port or mDNS name
	state     string // device, unauthorized, offline, ...
}

func (d device) network() bool {
	return strings.Contains(d.transport, ":") || strings.Contains(d.transport, "._adb-tls-connect.")
}

// ADBPath is the adb the bridge runs. Setup records an absolute path in
// UCLIP_ADB so the service finds adb even when it is not on PATH.
func ADBPath() string {
	if p := os.Getenv("UCLIP_ADB"); p != "" {
		return p
	}
	return "adb"
}

// In the service, use an explicit loopback host so adb clients cannot
// auto-start the shared server inside uclip.service. Leave custom endpoints
// and foreground adb clients under the user's control.
func managedServer() bool {
	return os.Getenv("INVOCATION_ID") != "" && os.Getenv("UCLIP_ADB") != "" &&
		os.Getenv("ADB_SERVER_SOCKET") == "" && os.Getenv("ANDROID_ADB_SERVER_ADDRESS") == ""
}

func adbCommand(ctx context.Context, args ...string) *exec.Cmd {
	if managedServer() {
		host := []string{"-H", "127.0.0.1"}
		if port := os.Getenv("ANDROID_ADB_SERVER_PORT"); port != "" {
			host = append(host, "-P", port)
		}
		args = append(host, args...)
	}
	return exec.CommandContext(ctx, ADBPath(), args...)
}

func adb(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := adbCommand(ctx, args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return out, fmt.Errorf("adb %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
		}
		return out, fmt.Errorf("adb %s: %w", args[0], err)
	}
	return out, nil
}

func devices(ctx context.Context) (list []device, restarted bool, err error) {
	out, err := adb(ctx, "devices")
	if err != nil && managedServer() && ctx.Err() == nil {
		// The server may disappear between polls. Start it in its own
		// scope only when needed so it survives UClip restarts.
		startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := exec.CommandContext(startCtx, "systemd-run", "--user", "--scope", "--quiet", "--collect", "--", ADBPath(), "start-server").Run(); err != nil {
			return nil, false, fmt.Errorf("start shared adb server: %w", err)
		}
		restarted = true
		out, err = adb(ctx, "devices")
	}
	if err != nil {
		return nil, restarted, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == "no" && fields[2] == "permissions" {
			list = append(list, device{fields[0], "no permissions"})
		} else if len(fields) == 2 && fields[0] != "List" {
			list = append(list, device{fields[0], fields[1]})
		}
	}
	return list, restarted, nil
}

func shell(ctx context.Context, transport, command string) (string, error) {
	out, err := adb(ctx, "-s", transport, "shell", command)
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), err
}

// xiaomiClipboardOp is HyperOS's own "read clipboard" app-op. Without it,
// the shell user only sees clips it wrote itself.
const xiaomiClipboardOp = "10053"

func xiaomi(ctx context.Context, transport string) bool {
	for _, prop := range []string{"ro.mi.os.version.name", "ro.miui.ui.version.name"} {
		if v, err := shell(ctx, transport, "getprop "+prop); err == nil && v != "" {
			return true
		}
	}
	return false
}

var inetAddr = regexp.MustCompile(`inet (\d+\.\d+\.\d+\.\d+)/`)

// enableWifi switches adbd to also listen on TCP 5555. The phone keeps
// this until it restarts; after a restart, plug in USB and rerun setup.
func enableWifi(ctx context.Context, transport string) (string, error) {
	out, _ := shell(ctx, transport, "ip -f inet addr show wlan0")
	m := inetAddr.FindStringSubmatch(out)
	if m == nil {
		return "", errors.New("connect the phone to Wi-Fi and rerun setup")
	}
	if _, err := adb(ctx, "-s", transport, "tcpip", "5555"); err != nil {
		return "", err
	}
	return m[1] + ":5555", nil
}
