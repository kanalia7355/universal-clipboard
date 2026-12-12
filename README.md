<img src="assets/icon.svg" width="64" height="64" alt="">

# UClip

Share plain text between Linux and iPhone using the normal system clipboards. **Nothing to install on the iPhone.** Keep your regular keyboard. You can leave the Mac turned off.

- **iPhone → Linux** — Select text, tap **Copy**, then press **Ctrl+V** on Linux.
- **Linux → iPhone** — Press **Ctrl+C**, then touch and hold in a text field and tap **Paste**.

UClip runs on Linux and connects to a trusted iPhone over USB or the local network. The iPhone connection works without Tailscale. [Desktop sync](#desktop-sync) supports additional Linux and macOS computers over Tailscale or a self-hosted relay.

## Linux and iPhone setup

Tested on iOS 27.2.1 with Developer Mode enabled. Use a computer you trust. Pairing gives it access to device services beyond the clipboard. Copied text, including sensitive text, can reach your configured UClip peers.

### 1. Install UClip on Linux

Run these commands from the repository root in your graphical session. You need systemd user services, Go 1.22 or later, `uv`, `usbmuxd`, and either `wl-clipboard` for Wayland or `xclip` for X11.

On Arch Linux or Omarchy with Wayland, install the dependencies with

```bash
sudo pacman -S --needed go wl-clipboard uv usbmuxd
```

Install or update the Linux daemon first, even if you previously used UClip with the iPhone app.

```bash
./scripts/install-linux.sh
~/.local/bin/uclip status
```

### 2. Pair the iPhone once

1. Connect one unlocked iPhone to Linux with a USB data cable. Tap **Trust** when prompted.
2. On iPhone, enable **Settings → Privacy & Security → Developer Mode**. Follow any restart and confirmation prompts, then unlock the phone. If the switch is missing, see [Troubleshooting](#troubleshooting).
3. Run the following commands on Linux. Use `--wifi` to enable wireless pairing, or omit it for USB only.

```bash
./scripts/install-iphone.sh --wifi
journalctl --user -u uclip-iphone -f
```

For wireless use, unplug the phone after pairing. Keep both devices on the same local network with Bonjour discovery available. Linux can use Ethernet. Look for **Connected via Wi-Fi** followed by **Ready for native text copy and paste**. Press **Ctrl+C** to leave the log viewer. Both services keep running and start automatically at login.

### 3. Try a fresh copy

Copy a short sentence in Notes and paste it into a Linux editor. Copy a different sentence in the editor and use **Paste** in Notes. The iPhone helper syncs plain text only. Images, files, and rich items without a primary plain-text representation may be skipped.

**Already using the old iPhone app?** Once the two tests pass, you can delete the app and remove the UClip keyboard. Leave Developer Mode and the computer pairing enabled.

## Manage iPhone sync

| Task | Run on Linux |
| --- | --- |
| Check both services | `systemctl --user status uclip uclip-iphone` |
| View recent connection messages | `journalctl --user -u uclip-iphone -n 20` |
| Pause iPhone sync | `systemctl --user stop uclip-iphone` |
| Resume iPhone sync | `systemctl --user start uclip-iphone` |
| Update the helper after wireless pairing | `./scripts/install-iphone.sh --reuse --wifi` |
| Stop sync and disable it at login | `systemctl --user disable --now uclip-iphone` |

Stopping the service leaves the computer trusted. To turn off Wi-Fi pairing, connect the phone by USB and run

```bash
~/.local/share/uclip/iphone/venv/bin/pymobiledevice3 lockdown wifi-connections off
```

## Troubleshooting

- **Developer Mode is missing.** With the unlocked iPhone connected by USB, run `uvx --python 3.13 pymobiledevice3@11.75.0 amfi reveal-developer-mode`. This [reveals the switch](https://doronz88.github.io/pymobiledevice3/latest/cli/amfi/#reveal-developer-mode). Enable it on the phone, then continue pairing.
- **Waiting for the paired iPhone.** Unlock the phone and try USB. If you installed `usbmuxd` while connected, unplug and reconnect the cable. For wireless use, check that the network allows Bonjour and connections between devices. The helper retries automatically.
- **A copy was missed.** Wait for the ready message and copy fresh text. Reconnecting leaves both existing clipboards alone. Copies made while disconnected are not replayed.
- **The pasteboard service is missing.** The phone needs a Developer Disk Image that provides the CoreDevice pasteboard service. The helper tries to mount a missing image and may need Internet access. An older mounted image may require updating.
- **The helper cannot reach UClip.** Check that the Linux daemon is current and `shortcuts_enabled` is `true` in `~/.config/uclip/config.json` (the default). This setting controls the local API used by the helper. No iOS Shortcut is required.

## How it works

```text
iPhone system clipboard
       ↕ CoreDevice over USB or local Wi-Fi
uclip-iphone on Linux
       ↕ localhost HTTP and server-sent events
uclip on Linux ↔ Wayland or X11 clipboard
       ↕ Tailscale or optional encrypted relay
uclip on macOS or another Linux computer
```

The [Linux helper](iphone/bridge.py) uses [pymobiledevice3](https://github.com/doronz88/pymobiledevice3) to receive iPhone clipboard change notifications. It sends new text to `/v1/ios/push` and listens to `/v1/ios/stream?live=1` for new desktop copies. The helper tracks iPhone clipboard revisions so its own writes do not bounce back to Linux.

## Desktop sync

For macOS, install Go and the Xcode Command Line Tools, then run

```bash
./scripts/install-macos.sh
~/.local/bin/uclip status
```

Desktop peers use Tailscale by default. For another Linux computer, run the Linux installer there. The desktop daemon also supports experimental image and file sync with `--images` and `--files`.

### Optional encrypted relay

```bash
# On the relay server
./scripts/install-relay.sh :8377

# Generate one shared secret for the desktop peers
uclip keygen

# On each desktop
uclip up --mode hybrid --relay http://<relay-host>:8377 --secret <secret>
```

## CLI reference

```bash
uclip up            # Run the desktop sync daemon
uclip status        # Show daemon health, peers, and sync counts
uclip peers         # List Tailscale peers
uclip doctor        # Check the clipboard backend and Tailscale
uclip copy "hello"  # Write text to the local clipboard
uclip paste         # Print the current clipboard
uclip keygen        # Generate a 256-bit shared secret
uclip relay         # Start a standalone encrypted relay
```
