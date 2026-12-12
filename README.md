<img src="assets/icon.svg" width="64" height="64" alt="">

# UClip

Copy plain text on an iPhone and paste it on Linux, or copy on Linux and tap **Paste** on iPhone. Use the normal system clipboards. The iPhone needs no app, custom keyboard, Mac, or Tailscale connection.

UClip can also [sync Linux and macOS desktops](#desktop-sync) over Tailscale or a self-hosted relay.

## Linux and iPhone setup

Run setup as your normal user in a graphical session with systemd user services. You'll need Go 1.26+, `usbmuxd`, and either `wl-clipboard` for Wayland or `xclip` for X11. On Arch Linux or Omarchy with Wayland, run

```bash
sudo pacman -S --needed go wl-clipboard usbmuxd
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

## Start and stop sync

Run `uclip stop` to stop background sync, including iPhone sync. Run `uclip start` to resume without pairing again. Both commands leave your login settings and any standalone relay unchanged. If you started `uclip up` in the foreground, press **Ctrl+C** in that terminal.

To pause iPhone sync and keep desktops syncing, run `uclip stop --iphone`. Resume it with `uclip start --iphone`, which also starts the desktop service if stopped. Stop any foreground daemon first. The pause survives login because it sets `iphone_enabled` in `~/.config/uclip/config.json`.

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

For foreground debugging, run `uclip stop`, then `uclip up --external-iphone`. In another terminal, run `uclip iphone` with `--wifi` if needed. Keep the daemon running while the bridge uses its local API. Custom `--config` paths, `--port` and `--listen` overrides skip the built-in phone bridge.

### Troubleshooting

- **Command not found after installing with Go.** If you use mise shims, run `mise reshim` and retry `uclip setup --iphone --wifi`.
- **Waiting for the paired iPhone.** Unlock the phone and try USB. Reconnect the cable if you installed `usbmuxd` while connected. For Wi-Fi, check that the network allows Bonjour and connections between devices.
- **A copy was missed.** Try fresh plain text. The helper skips images, files, some rich items, and anything copied while disconnected. Reconnecting leaves both existing clipboards alone.
- **The pasteboard service is missing.** The helper tries to mount a Developer Disk Image. It caches verified images from [DeveloperDiskImage](https://github.com/doronz88/DeveloperDiskImage) and may send device identifiers and a nonce to Apple for signing. An older mounted image may require updating.
- **The helper cannot reach UClip.** Check `uclip status` and run `uclip start --iphone` in case iPhone sync is paused.

The [Go bridge](internal/iphone) uses [go-ios](https://github.com/danielpaulus/go-ios) for device protocols and a userspace CoreDevice tunnel to access the pasteboard over USB or local Wi-Fi. It pushes phone copies to `/v1/ios/push` and receives new desktop copies from `/v1/ios/stream`. Both endpoints accept only loopback connections. The helper tracks clipboard revisions to avoid sending its own writes back to Linux.

## Desktop sync

Install Go 1.26+ and the Xcode Command Line Tools on macOS. On Linux, use the graphical session and clipboard tools above. Desktop-only installs can skip `usbmuxd`.

On each desktop, sign in to Tailscale with the same account and run

```bash
go install github.com/narasaka/universal-clipboard/cmd/uclip@latest
uclip setup
uclip status
```

From a checkout, `make install` builds and starts the desktop service. Linux uses systemd and macOS uses a LaunchAgent. The iPhone setup already includes the desktop service.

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
uclip start         # Resume background sync (--iphone also enables iPhone sync)
uclip stop          # Stop background sync until started again or next login
                    # (--iphone: pause one phone, also after login)
uclip up            # Run sync in the foreground (Ctrl+C to stop)
uclip status        # Show daemon health, peers, and sync counts
uclip peers         # List Tailscale peers
uclip doctor        # Check the clipboard backend and Tailscale
uclip copy "hello"  # Write text to the local clipboard
uclip paste         # Print the current clipboard
uclip keygen        # Generate a 256-bit shared secret
uclip relay         # Run a standalone relay in the foreground
```

Setup already starts UClip. Running `uclip up` again confirms the daemon is running and leaves its settings unchanged.

Desktop sync also supports experimental image and file transfers with `uclip up --images --files`.

## Development

`make build` produces `dist/uclip`. Run `make test` for the full Go test suite with race detection or `make test-iphone` for just the bridge tests. Both use simulated devices and require no phone.
