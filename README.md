<img src="assets/icon.svg" width="64" height="64" alt="">

# UClip

**Universal clipboard for Linux, iPhone, Android, and macOS — with no app installed on your phone.**

Most clipboard sync tools make you install a companion app on your phone, switch to a custom keyboard, or open an app just to send a clip. UClip skips all of that. It talks directly to your iPhone or Android phone over USB or local Wi-Fi using built-in device protocols, so you just copy and paste with the native system clipboard.

- **Zero phone apps:** Nothing to install on iOS or Android — no companion app, custom keyboard, cloud account, Mac, or Tailscale required for phone sync.
- **Seamless phone & desktop sync:** Copy plain text on iPhone or Android and paste on Linux (or vice versa). Pair both phones to Linux and copies flow between iPhone and Android too.
- **Desktop-to-desktop sync:** Sync Linux and macOS clipboards over Tailscale or a self-hosted encrypted relay.
- **Single background daemon:** On Linux, one `uclip` user service handles Wayland (with data-control) or X11/XWayland alongside both phone bridges.

## Install

Requires **Go 1.26+** with Go's binary directory on your `PATH` (typically `~/go/bin`).

```bash
go install github.com/narasaka/universal-clipboard/cmd/uclip@latest
```

Platform prerequisites:

| Platform | Requirements |
| --- | --- |
| **Linux + iPhone** | `usbmuxd` and a graphical session with systemd user services (e.g. `sudo pacman -S --needed go usbmuxd`) |
| **Linux + Android** | USB device permissions (e.g. `sudo pacman -S --needed go android-udev`); Android 10+ |
| **macOS** | Xcode Command Line Tools |

> From a local checkout, `make install` builds and runs setup (pass `SETUP_FLAGS="--iphone --wifi"` or `"--android --wifi"` as needed).

## Setup

### iPhone + Linux

Only pair with a computer you trust. Pairing grants access to device services beyond the clipboard, and copied text can reach your configured UClip peers.

```bash
uclip setup --iphone --wifi
```

Omit `--wifi` for USB only. Initial trust always requires a USB data cable.

1. Connect **one unlocked iPhone** by USB and tap **Trust** if prompted.
2. If prompted for Developer Mode, enable **Settings → Privacy & Security → Developer Mode**, restart, unlock, and press **Enter** in the terminal.
3. Unplug for Wi-Fi sync (keep both devices on the same network with Bonjour available).

Verify the connection with `journalctl --user -u uclip -f` and wait for **Ready for native text copy and paste**. To turn off wireless access later, reconnect via USB and run `uclip iphone disable-wifi`.

### Android + Linux

Only enable USB debugging on a computer you trust. UClip speaks the Android debugging protocol directly, so `adb` does not need to be installed.

```bash
uclip setup --android --wifi
```

Omit `--wifi` for USB only. Use `--wifi` only on trusted networks (it enables adb over TCP until reboot; after rebooting the phone, reconnect USB and rerun setup).

1. Enable **Developer options → USB debugging** on the phone.
2. Connect by USB data cable, unlock, and tap **Allow** (check **Always allow from this computer**).
3. Unplug for Wi-Fi sync (keep both devices on the same network).

Verify with `journalctl --user -u uclip -f` and wait for **android: connected via USB** (or Wi-Fi).

Notes:
- **Android Studio / scrcpy / Android 11+ Wireless debugging:** To share an existing `adb` server, run `uclip stop`, start your `adb` server (and `adb pair`/`adb connect` for Wireless debugging), then run `uclip start`.
- **Android 12+ clipboard notice:** Hide the *"Shell pasted from your clipboard"* toast under **Settings → Privacy → Show clipboard access** (applies to all apps).
- **Xiaomi / Redmi / POCO (HyperOS, MIUI):** Setup automatically grants the shell clipboard permission (`10053`) needed for phone-to-Linux sync.

### Linux & macOS desktops

Sign in to Tailscale with the same account on each desktop, then run:

```bash
uclip setup
uclip status
```

Setup installs and starts a systemd user service on Linux or a LaunchAgent on macOS. Either phone setup above already includes desktop sync.

#### Optional encrypted relay

Run a relay on a Linux server with `uclip setup --relay :8377`, generate a shared secret once with `uclip keygen`, add it to `~/.config/uclip/config.json` on each desktop, and rerun `uclip setup`:

```json
{
  "mode": "hybrid",
  "relay_url": "http://your-relay-host:8377",
  "secret": "your-generated-secret"
}
```

Use `"relay"` for relay-only sync or `"hybrid"` to keep Tailscale discovery.

## Usage

| Command | Description |
| --- | --- |
| `uclip status` | Show daemon health, peers, and sync counts |
| `uclip start` / `uclip stop` | Resume or stop background sync (add `--iphone` or `--android` to toggle one phone persistently) |
| `uclip upgrade` | Install the latest stable release (`--check` to check only) |
| `uclip up` | Run sync in the foreground (`--images --files` enables experimental desktop media sync) |
| `uclip copy "hello"` / `uclip paste` | Write to or read from the local clipboard |
| `uclip peers` / `uclip doctor` | List Tailscale peers or diagnose clipboard and Tailscale setup |
| `uclip version` | Print the installed version |

On Linux, check live logs with `journalctl --user -u uclip -f` and service status with `systemctl --user status uclip`. Run `uclip setup --help` for all setup flags.

## Troubleshooting

- **`uclip: command not found`**: Ensure `~/go/bin` is on your `PATH`. If you use mise shims, run `mise reshim`.
- **Waiting for a paired phone**: Unlock the phone and verify the USB data cable/permissions. For Wi-Fi, make sure both devices share the same network (Bonjour enabled for iPhone; rerun `uclip setup --android --wifi` after an Android reboot).
- **A copy was missed**: Phone sync handles fresh plain text only (up to 256 KiB on Android, skipping clips marked sensitive) and does not backfill copies made while disconnected.
- **iPhone pasteboard service missing**: UClip automatically fetches and mounts a verified Developer Disk Image; ensure internet access is available on first run.
- **Revoking phone access**: On Android, pause sync (`uclip stop --android`), delete `~/.config/uclip/android.json`, and revoke USB debugging on the phone. On iPhone, run `uclip iphone disable-wifi` over USB or reset trusted computers on the phone.

## Development

- `make build` builds `dist/uclip`.
- `make test` runs the full Go test suite with race detection (`make test-iphone` and `make test-android` test each bridge with simulated devices).
- `make android-server` rebuilds the prebuilt `internal/android/uclip-server.dex` helper (requires JDK 17, Android SDK platform 36, and build-tools 36.0.0).

## License

UClip is licensed under the [MIT License](LICENSE).
