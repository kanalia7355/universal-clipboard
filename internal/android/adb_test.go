package android

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestNetworkTransport(t *testing.T) {
	for transport, want := range map[string]bool{
		"R5CT0000000":       false,
		"emulator-5554":     false,
		"192.168.1.20:5555": true,
		"adb-R5CT0000000-AbCdEf._adb-tls-connect._tcp": true,
	} {
		if got := (device{transport: transport}).network(); got != want {
			t.Errorf("%s: got %v, want %v", transport, got, want)
		}
	}
}

func fakeADB(t *testing.T, body string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "adb")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nset -eu\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("UCLIP_ADB", bin)
}

func TestFindRechecksReusedAddress(t *testing.T) {
	fakeADB(t, `
case "$1" in
  devices) echo 'List of devices attached'; echo '192.0.2.8:5555 device' ;;
  -s) echo "$SERIAL" ;;
  *) exit 1 ;;
esac
`)
	f := finder{pairing: Pairing{Serial: "paired"}}
	for _, serial := range []string{"other", "paired", "other"} {
		t.Setenv("SERIAL", serial)
		transport, _, err := f.find(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if (transport != "") != (serial == "paired") {
			t.Errorf("serial %s, selected %q", serial, transport)
		}
	}
}

func TestPairUSBWithWirelessDebugging(t *testing.T) {
	fakeADB(t, `
case "$1" in
  devices) echo 'List of devices attached'; echo '192.0.2.8:5555 device'; echo 'emulator-5554 device'; echo 'usbphone device'; exit ;;
esac
[ "$2" = usbphone ] || exit 1
case "$4" in
  'getprop ro.serialno') echo paired ;;
  'getprop ro.build.version.sdk') echo 36 ;;
  'ip -f inet addr show wlan0') echo 'inet 192.0.2.4/24' ;;
  5555) [ "$3" = tcpip ] ;;
esac
`)
	p, err := Pair(t.Context(), true)
	if err != nil || p.Serial != "paired" || p.Address != "192.0.2.4:5555" {
		t.Fatalf("pair USB: %+v, %v", p, err)
	}
}

func TestSessionRejectsWrongPhoneAndEarlyClipboard(t *testing.T) {
	fakeADB(t, `
case "$4" in
  -T) case "$5" in
    *'cat > '*) cat >/dev/null ;;
    *) echo "$SERIAL"; echo "CLIP ZGF0YQ==" ;;
  esac ;;
esac
`)
	for _, serial := range []string{"other", "paired"} {
		t.Setenv("SERIAL", serial)
		ready, err := session(t.Context(), "192.0.2.8:5555", "paired", "Wi-Fi", "", 1024)
		if ready || err == nil || strings.Contains(err.Error(), "ZGF0YQ") || strings.Contains(err.Error(), "other") {
			t.Fatalf("unexpected startup error: %v", err)
		}
		if strings.Contains(err.Error(), "identity") != (serial == "other") {
			t.Errorf("incorrect identity check: %v", err)
		}
	}
}

func TestFindPrefersUSB(t *testing.T) {
	fakeADB(t, `
case "$1" in
 devices) echo '192.0.2.8:5555 device'; echo 'usbphone device' ;;
 -s) echo paired ;;
esac
`)
	f := finder{pairing: Pairing{Serial: "paired"}}
	if got, link, err := f.find(t.Context()); err != nil || got != "usbphone" || link != "USB" {
		t.Fatalf("chose %q (%s)", got, link)
	}
}

func TestReconnectOnlySavedOfflineAddress(t *testing.T) {
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("ADB_LOG", log)
	fakeADB(t, `
case "$1" in
 devices) echo '192.0.2.8:5555 offline'; echo '192.0.2.9:5555 offline' ;;
 *) echo "$@" >>"$ADB_LOG" ;;
esac
`)
	f := finder{pairing: Pairing{Serial: "paired", Address: "192.0.2.8:5555"}}
	f.find(t.Context())
	f.find(t.Context())
	if got, err := os.ReadFile(log); err != nil || string(got) != "disconnect 192.0.2.8:5555\nconnect 192.0.2.8:5555\n" {
		t.Fatalf("unexpected reconnect attempts: %s (%v)", got, err)
	}
}

func TestPairRejectsUnsupportedDevices(t *testing.T) {
	fakeADB(t, `
case "$1" in
 devices) echo "$DEVICES" ;;
 -s) case "$4" in
  "getprop ro.serialno") echo test ;;
  "getprop ro.build.version.sdk") echo 28 ;;
 esac ;;
esac
`)
	for list, want := range map[string]string{"one device\ntwo device": "only one", "one no permissions (missing udev rules)": "udev", "one device": "Android 10"} {
		t.Setenv("DEVICES", list)
		if _, err := Pair(t.Context(), false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %s", list, err, want)
		}
	}
}

func TestServiceRecoversSharedServerBetweenPolls(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	fakeADB(t, `
case "$*" in
  "-H 127.0.0.1 -P 15041 devices") test -f "$HOME/running" ;;
  *) exit 1 ;;
esac
`)
	t.Setenv("INVOCATION_ID", "test")
	t.Setenv("ADB_SERVER_SOCKET", "")
	t.Setenv("ANDROID_ADB_SERVER_ADDRESS", "")
	t.Setenv("ANDROID_ADB_SERVER_PORT", "15041")
	scope := `#!/bin/sh
[ "$*" = "--user --scope --quiet --collect -- $UCLIP_ADB start-server" ] || exit 1
echo started >> "$HOME/starts"
touch "$HOME/running"
`
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(scope), 0755); err != nil {
		t.Fatal(err)
	}
	f := finder{pairing: Pairing{Serial: "paired"}}
	for range 2 {
		for range 2 {
			if _, _, err := f.find(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(dir, "running")); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "starts")); err != nil || string(got) != "started\nstarted\n" {
		t.Fatalf("expected one scoped start per outage, got %q (%v)", got, err)
	}
}

func TestStartupBackoff(t *testing.T) {
	for _, scenario := range []string{"discovery", "flapping", "flapping-after-poll", "push", "helper"} {
		t.Run(scenario, func(t *testing.T) { testStartupBackoff(t, scenario) })
	}
}

func testStartupBackoff(t *testing.T, scenario string) {
	t.Setenv("SCENARIO", scenario)
	log := filepath.Join(t.TempDir(), "attempts")
	t.Setenv("ADB_LOG", log)
	fakeADB(t, `
case "$1" in
  devices)
    printf . >> "$ADB_LOG"
    [ "$SCENARIO" != discovery ] || exit 1
    echo "usb device" ;;
  -H)
    # Die either immediately after the restart check or one poll later.
    if [ -e "$ADB_LOG.extra" ]; then
      rm "$ADB_LOG.extra"
    else
      test -e "$ADB_LOG.running" && rm "$ADB_LOG.running"
    fi ;;
  -s)
    case "$4" in
      'getprop ro.serialno') echo paired ;;
      -T) case "$5" in
        *'cat > '*) [ "$SCENARIO" != push ] && cat >/dev/null ;;
        *) echo paired; echo "ERR IllegalStateException" ;;
      esac ;;
    esac ;;
esac
`)
	if strings.HasPrefix(scenario, "flapping") {
		dir := t.TempDir()
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		t.Setenv("INVOCATION_ID", "test")
		t.Setenv("ADB_SERVER_SOCKET", "")
		t.Setenv("ANDROID_ADB_SERVER_ADDRESS", "")
		script := `#!/bin/sh
printf . >> "$ADB_LOG"
touch "$ADB_LOG.running"
if [ "$SCENARIO" = flapping-after-poll ]; then touch "$ADB_LOG.extra"; fi
`
		if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		if err := Run(ctx, Pairing{Serial: "paired"}, 0, 1024); err != context.DeadlineExceeded {
			t.Fatal(err)
		}
	})
	// Failures at 0, 3, 9, 21, 45, 93 and 153 seconds (one-minute cap).
	// One extra healthy poll adds 3s between failures, still seven starts.
	if attempts, err := os.ReadFile(log); err != nil || len(attempts) != 7 {
		t.Fatalf("expected 7 attempts, got %d (%v)", len(attempts), err)
	}
}

func TestDiscoveryRecoversAfterStablePolling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "polls")
	t.Setenv("ADB_LOG", path)
	fakeADB(t, `
printf . >> "$ADB_LOG"
polls=$(cat "$ADB_LOG")
# Two outages separated by twenty successful three-second polls.
[ "${#polls}" -gt 2 ] && [ "${#polls}" -le 22 ]
`)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 74*time.Second)
		defer cancel()
		if err := Run(ctx, Pairing{Serial: "paired"}, 0, 1024); err != context.DeadlineExceeded {
			t.Fatal(err)
		}
	})
	// Fail at 0s and 3s. Healthy polls run from 9s through 66s. After
	// failing again at 69s, retry at 72s instead of waiting another 12s.
	if polls, err := os.ReadFile(path); err != nil || len(polls) != 24 {
		t.Fatalf("expected 24 polls, got %d (%v)", len(polls), err)
	}
}
