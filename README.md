<img src="assets/icon.svg" width="64" height="64" alt="">

# UClip

Copy plain text on an iPhone or Android phone and paste it on Linux, or copy on Linux and paste on the phone. Use the normal system clipboards. The phone needs no app, custom keyboard, Mac, or Tailscale connection. With both phones paired, copies also flow between them through Linux.

For Android, jump to [Linux and Android setup](#linux-and-android-setup).

UClip can also [sync Linux and macOS desktops](#desktop-sync) over Tailscale or a self-hosted relay.

On Linux, one `uclip up` process owns the desktop clipboard and runs both phone bridges. It talks directly to Wayland (with data-control support) or X11, including XWayland. It can use existing system services such as Tailscale, `usbmuxd` for iPhone, or a shared adb server for Android. The Android helper runs on the phone.

## Linux and iPhone setup

Run setup as your normal user in a graphical session with systemd user services. You'll need Go 1.26+ and `usbmuxd`. On Arch Linux or Omarchy with Wayland, run

```bash
sudo pacman -S --needed go usbmuxd
```

Only pair with a computer you trust. Pairing grants access to device services beyond the clipboard, and copied text can reach your configured UClip peers.

```bash
go install github.com/narasaka/universal-clipboard/cmd/uclip@latest
uclip setup --iphone --wifi
```

Run `uclip version` to check the installed release. To install a specific release, replace `@latest` with its tag, for example `@v0.3.0`.

Go's binary directory must be on your `PATH`. It defaults to `~/go/bin` unless you set `GOBIN` or `GOPATH`. **From a checkout**, you can replace both commands with `make install SETUP_FLAGS="--iphone --wifi"`. This installs to `~/.local/bin` by default.

1. Connect **one unlocked iPhone by USB** using a data cable. Setup waits up to two minutes and continues automatically. Tap **Trust** if prompted.
2. If Developer Mode is off, UClip tries to reveal the switch. Enable **Settings → Privacy & Security → Developer Mode**, restart, unlock, and confirm. Press **Enter** in the terminal when the same phone is connected again.
3. After setup finishes, unplug the phone for Wi-Fi sync. Keep both devices on the same network with Bonjour discovery available. The computer can use Ethernet.

For **USB only**, omit `--wifi`. The [initial trust exchange requires USB](https://doronz88.github.io/pymobiledevice3/latest/internals/idevice-protocol-layers/), even for wireless use. Scanning a QR code can't establish that trust.

Setup starts the `uclip` user service now and at login. It runs `uclip up`, which syncs the desktop clipboard and runs iPhone sync with your chosen connection options. Follow the connection with

```bash
journalctl --user -u uclip -f
```

Once you see **Ready for native text copy and paste**, copy a sentence in Notes and paste it into a Linux editor. Try a different sentence in the other direction. Press **Ctrl+C** to leave the log viewer. Sync keeps running.

## Linux and Android setup

Android 10 or newer works over USB or Wi-Fi. You'll need Go 1.26+ and permission to access the phone over USB. On Arch Linux or Omarchy, install the USB device rules with

```bash
sudo pacman -S --needed go android-udev
```

Only allow USB debugging for a computer you trust. It grants that computer broad control of the phone, and copied text can reach your configured UClip peers.

```bash
go install github.com/narasaka/universal-clipboard/cmd/uclip@latest
uclip setup --android --wifi
```

1. On the phone, open **Settings → About phone** and tap **Build number** seven times. Then turn on **Settings → System → Developer options → USB debugging**.
2. Connect the phone by USB with a data cable. Setup waits up to two minutes. Unlock the phone and tap **Allow** on the USB debugging prompt. Check **Always allow from this computer** so the service can reconnect on its own.
3. After setup finishes, unplug the phone for Wi-Fi sync. Keep both devices on the same network.

Use `--wifi` only on trusted networks. It enables adb over TCP until reboot, even when sync is paused. On Android 11 or newer, prefer **Wireless debugging**.

For **USB only**, omit `--wifi`. With `--wifi`, UClip switches the phone to adb TCP port 5555 and saves its address. After rebooting the phone, stop UClip, reconnect the cable and rerun `uclip setup --android --wifi`. UClip checks the hardware serial on every connection. Use `--reuse` to keep the saved settings and skip USB enrollment.

**Direct connection.** When no adb server is running, UClip speaks the Android debugging protocol itself. You can leave Android platform-tools uninstalled. On first direct USB setup, UClip saves its own private key in `~/.config/uclip/android.key`. Keep this file private. If you paired through an existing adb server, including on a previous version, keep that server running for sync. To switch to direct sync, run `uclip stop`, stop the shared adb server, then run `uclip setup --android` over USB and approve UClip on the phone. Add `--wifi` to keep Wi-Fi enabled. UClip leaves the other server’s private key alone.

**Sharing with Android Studio or scrcpy.** Only one program can own the USB debugging interface at a time. Run `uclip stop` before pairing again or switching to another USB client. Start your usual adb server first, then run `uclip start`. UClip uses the existing server directly without launching or stopping it. Android 11+ **Wireless debugging** also uses an existing server. After USB setup, use platform-tools to run `adb pair` and `adb connect` for that phone.

Each time the phone connects, UClip copies a small [clipboard helper](internal/android/server/src/dev/uclip/Server.java) to `/data/local/tmp` and runs it as the adb shell user, the same way scrcpy does. The shell user may read the clipboard in the background. The helper stops when the connection closes. Its file stays in the temporary directory. Like the iPhone bridge, the [Android bridge](internal/android) pushes phone copies to `/v1/android/push` and receives new desktop copies from `/v1/android/stream`. Both endpoints accept only loopback connections.

On Android 12 and newer, the phone shows **Shell pasted from your clipboard** once for each new copy UClip picks up. To hide it, turn off **Settings → Privacy → Show clipboard access**. This hides the notice for every app, not just UClip. Follow the connection with

```bash
journalctl --user -u uclip -f
```

Once you see **android: connected via USB, ready for copy and paste** (or Wi-Fi), copy a sentence on the phone and paste it into a Linux editor. Try a different sentence in the other direction.

To pause only Android sync, run `uclip stop --android`. Run `uclip start --android` to resume.

`uclip upgrade` keeps the pairing, which lives in `~/.config/uclip/android.json`. To forget the phone on Linux, pause Android sync and remove that file. To revoke access, turn off **USB debugging** or tap **Revoke USB debugging authorizations** on the phone.

**Xiaomi, Redmi and POCO phones (HyperOS, MIUI).** These phones hide other apps' copies from adb, so phone-to-computer sync needs Xiaomi's own read-clipboard permission. Setup grants permission 10053 for the shell user and prints a notice. To undo it with platform-tools, run `adb shell appops set com.android.shell 10053 ignore`.

**Troubleshooting.** If the log stays on **android: waiting for the paired phone**, check the data cable, USB permissions and debugging approval. If you already use a shared server, check `adb devices` for an offline or unauthorized phone. A missing Wi-Fi phone usually restarted or changed networks, so plug it in and rerun setup. After repeated adb or helper startup failures, UClip waits up to a minute between retries. The helper syncs plain text up to 256 KiB or your configured limit, whichever is smaller. It skips clips marked sensitive by Android apps.

## Start and stop sync

Run `uclip stop` to stop background sync, including iPhone and Android sync. Run `uclip start` to resume without pairing again. Both commands leave your login settings and any standalone relay unchanged. If you started `uclip up` in the foreground, press **Ctrl+C** in that terminal before running `uclip setup` or changing phone sync settings. A service restart cannot apply settings to a foreground process.

To pause one phone and keep the rest syncing, run `uclip stop --iphone` or `uclip stop --android`. Resume it with `uclip start --iphone` or `uclip start --android`. Resuming starts the desktop service if stopped. The pause survives login because it sets `iphone_enabled` or `android_enabled` in `~/.config/uclip/config.json`.

### Manage iPhone sync

| Task | Run on Linux |
| --- | --- |
| Check the service | `systemctl --user status uclip` |
| View recent connection messages | `journalctl --user -u uclip -n 20` |
| Pause iPhone sync | `uclip stop --iphone` |
| Resume iPhone sync | `uclip start --iphone` |

To enable wireless access for the first time, connect the phone by USB and run `uclip setup --iphone --wifi`.

Stopping sync leaves the computer trusted. To turn off wireless access on the phone, connect it by USB and run

```bash
uclip iphone disable-wifi
```

## Upgrade UClip

Starting with v0.3.0, run `uclip upgrade --check` to check for a newer stable release or `uclip upgrade` to install it. UClip uses Go to build and verify the release, then replaces the executable you ran. It restarts active background services set up with that executable and keeps your settings and pairing. Restart any foreground commands yourself.

**Coming from an older version?** Rerun `go install github.com/narasaka/universal-clipboard/cmd/uclip@latest` first. Then run `uclip setup --iphone --reuse --wifi` to switch from the Python helper to the Go bridge without pairing again. Omit `--wifi` for USB only. Desktop-only users can run `uclip setup`. UClip leaves the previous Python environment untouched.

**Upgrading from v0.3.0?** An upgrade keeps the separate iPhone service and its current state. Run `uclip setup` to move an active, enabled service into the desktop daemon and preserve its Wi-Fi setting. A stopped or disabled service stays that way. To explicitly migrate it, run `uclip setup --iphone --reuse --wifi` (omit `--wifi` for USB only). If you paused sync in UClip, setup preserves the pause until `uclip start --iphone`.

For foreground debugging, run `uclip stop`, then `uclip up --external-iphone`. In another terminal, run `uclip iphone` with `--wifi` if needed. Keep the daemon running while the bridge uses its local API. Custom `--config` paths, `--port` and `--listen` overrides skip both built-in phone bridges.

### Troubleshooting

- **Command not found after installing with Go.** If you use mise shims, run `mise reshim` and retry `uclip setup --iphone --wifi`.
- **Waiting for the paired iPhone.** Unlock the phone and try USB. Reconnect the cable if you installed `usbmuxd` while connected. For Wi-Fi, check that the network allows Bonjour and connections between devices.
- **A copy was missed.** Try fresh plain text. The helper skips images, files, some rich items, and anything copied while disconnected. Reconnecting leaves both existing clipboards alone.
- **The pasteboard service is missing.** The helper tries to mount a Developer Disk Image. It caches verified images from [DeveloperDiskImage](https://github.com/doronz88/DeveloperDiskImage) and may send device identifiers and a nonce to Apple for signing. An older mounted image may require updating.
- **The helper cannot reach UClip.** Check `uclip status` and run `uclip start --iphone` in case iPhone sync is paused.

The [Go bridge](internal/iphone) uses [go-ios](https://github.com/danielpaulus/go-ios) for device protocols and a userspace CoreDevice tunnel to access the pasteboard over USB or local Wi-Fi. It pushes phone copies to `/v1/ios/push` and receives new desktop copies from `/v1/ios/stream`. Both endpoints accept only loopback connections. The helper tracks clipboard revisions to avoid sending its own writes back to Linux.

## Desktop sync

Install Go 1.26+ and the Xcode Command Line Tools on macOS. On Linux, use Go 1.26+ in a graphical session with systemd user services. UClip queries the Tailscale service over its local socket. Set `TS_SOCKET` before setup for a custom socket path.

On each desktop, sign in to Tailscale with the same account and run

```bash
go install github.com/narasaka/universal-clipboard/cmd/uclip@latest
uclip setup
uclip status
```

From a checkout, `make install` builds and starts the desktop service. Linux uses systemd and macOS uses a LaunchAgent. Either phone setup includes the desktop service.

### Optional encrypted relay

On a separate Linux server, install the binary with `go install` as above and run `uclip setup --relay :8377` to start the relay as a user service.

Generate a shared secret once with `uclip keygen`. On each desktop, set `mode`, `relay_url`, and `secret` in `~/.config/uclip/config.json`, then rerun setup. Use `relay` for relay-only sync or `hybrid` to keep Tailscale discovery.

```json
{
  "mode": "hybrid",
  "relay_url": "http://your-relay-host:8377",
  "secret": "replace-with-the-same-generated-secret-on-each-desktop"
}
```

## CLI reference

```bash
uclip version       # Print the installed CLI version
uclip setup --help  # Show service setup options
uclip start         # Resume background sync (--iphone or --android also enables that phone)
uclip stop          # Stop background sync until started again or next login
                    # (--iphone or --android: pause one phone, also after login)
uclip up            # Run sync in the foreground (Ctrl+C to stop)
uclip status        # Show daemon health, peers, and sync counts
uclip peers         # List Tailscale peers
uclip doctor        # Check the clipboard backend and Tailscale
uclip copy "hello"  # Write text to the local clipboard
uclip paste         # Print the current clipboard
uclip keygen        # Generate a 256-bit shared secret
uclip relay         # Run a standalone relay in the foreground
```

On Linux, `uclip copy` hands the selection to the running daemon through a private socket in `$XDG_RUNTIME_DIR`. For standalone copies when the daemon is off, install `wl-clipboard` on Wayland or `xclip` on X11 so the selection remains available after the command exits.

Setup already starts UClip. Running `uclip up` again confirms the daemon is running and leaves its settings unchanged.

Desktop sync also supports experimental image and file transfers with `uclip up --images --files`.

## Development

`make build` produces `dist/uclip`. The Android helper ships prebuilt as `internal/android/uclip-server.dex`. After changing its Java source, run `make android-server`, using JDK 17, Android SDK platform 36 and build-tools 36.0.0. Run `make test` for the full Go test suite with race detection, or `make test-iphone` or `make test-android` for one bridge's tests. The bridge tests use simulated devices and require no phone. Linux clipboard tests use an isolated X server when Xvfb is available.

## License

UClip is licensed under the [MIT License](LICENSE).
