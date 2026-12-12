package android

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Pairing identifies the paired phone. Serial is its hardware serial
// (ro.serialno), which stays the same whether adb reaches it over USB or Wi-Fi.
type Pairing struct {
	Serial    string `json:"serial"`
	USBSerial string `json:"usb_serial,omitempty"`
	Address   string `json:"address,omitempty"` // ip:port for adb tcpip, if enabled
}

// Pair waits for one authorized phone on USB and returns its pairing.
func Pair(ctx context.Context, wifi bool) (Pairing, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	fmt.Fprintln(os.Stderr, "Waiting for an Android phone over USB (2 min, Ctrl+C to cancel).")
	fmt.Fprintln(os.Stderr, "On the phone, turn on Settings > Developer options > USB debugging.")
	var phone device
	hinted := false
	for {
		list, _, err := devices(ctx)
		if err != nil {
			return Pairing{}, err
		}
		var usb, emulators []device
		for _, d := range list {
			if strings.HasPrefix(d.transport, "emulator-") {
				emulators = append(emulators, d)
			} else if !d.network() {
				usb = append(usb, d)
			}
		}
		// A physical phone takes precedence over development emulators.
		if len(usb) == 0 {
			usb = emulators
		}
		if len(usb) == 1 && usb[0].state == "no permissions" {
			return Pairing{}, errors.New("adb cannot access the USB device. Check Android udev rules and reconnect the phone")
		}
		if len(usb) > 1 {
			return Pairing{}, errors.New("leave only one Android phone connected by USB and retry")
		}
		if len(usb) == 1 && usb[0].state == "device" {
			phone = usb[0]
			break
		}
		if len(usb) == 1 && usb[0].state == "unauthorized" && !hinted {
			fmt.Fprintln(os.Stderr, "Unlock the phone and tap Allow on the USB debugging prompt.")
			hinted = true
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return Pairing{}, errors.New("no authorized Android phone found. Check the USB data cable and USB debugging, then rerun setup")
			}
			return Pairing{}, errors.New("Android pairing canceled")
		case <-time.After(time.Second):
		}
	}

	if phone.usb != nil && phone.transport == "" && !wifi {
		return Pairing{}, errors.New("no USB serial available to identify the phone. Start a shared adb server and retry setup")
	}
	conn, err := phone.connect(ctx, true)
	if err != nil {
		return Pairing{}, err
	}
	defer conn.Close()
	serial, err := shell(ctx, conn, "getprop ro.serialno")
	if err != nil {
		return Pairing{}, fmt.Errorf("read phone serial: %w", err)
	}
	if serial == "" || serial == "unknown" {
		return Pairing{}, errors.New("phone has no usable hardware serial")
	}
	model, _ := shell(ctx, conn, "getprop ro.product.model")
	release, _ := shell(ctx, conn, "getprop ro.build.version.release")
	sdk, _ := shell(ctx, conn, "getprop ro.build.version.sdk")
	api, err := strconv.Atoi(sdk)
	if err != nil {
		return Pairing{}, errors.New("could not read Android API level")
	}
	if api < 29 {
		return Pairing{}, fmt.Errorf("Android %s is too old. UClip needs Android 10 or newer", release)
	}
	if xiaomi(ctx, conn) {
		// HyperOS and MIUI hide other apps' copies from adb unless this
		// Xiaomi permission (MIUIOP 10053, read clipboard) is allowed.
		if _, err := shell(ctx, conn, "appops set com.android.shell "+xiaomiClipboardOp+" allow"); err != nil {
			return Pairing{}, fmt.Errorf("allow clipboard reads on this Xiaomi phone: %w", err)
		}
		fmt.Fprintln(os.Stderr, "Allowed adb to read the clipboard (Xiaomi permission MIUIOP 10053).")
	}
	pairing := Pairing{Serial: serial}
	if phone.transport != serial && !strings.HasPrefix(phone.transport, "emulator-") {
		pairing.USBSerial = phone.transport
	}
	if wifi {
		addr, err := enableWifi(ctx, conn)
		if err != nil {
			return Pairing{}, err
		}
		pairing.Address = addr
	}
	fmt.Fprintf(os.Stderr, "Paired %s on Android %s.\n", model, release)
	if api >= 31 {
		fmt.Fprintln(os.Stderr, `Android shows "Shell pasted from your clipboard" for each copy UClip syncs.`)
		fmt.Fprintln(os.Stderr, "To hide it for all apps, turn off Settings > Privacy > Show clipboard access.")
	}
	return pairing, nil
}
