<img src="assets/icon.svg" width="64" height="64" alt="">

# uclip — Universal Clipboard (Linux ↔ iOS ↔ macOS)

Fast, text-first clipboard sync across **Linux**, **iOS**, and **macOS** over **Tailscale** (or an optional self-hosted zero-knowledge **E2EE relay**).

> **v1 Scope**: Plain UTF-8 text sync by default (`sync_images: false`, `sync_files: false`). Media/image/file support is built into the core protocol and can be toggled on later via `--images` / `--files`.

---

## Architecture

```text
  Linux (Wayland / X11)
        │  wl-paste --watch / wl-copy
        ▼
   uclip daemon  ◄══════ Tailscale WireGuard (or E2EE Relay) ══════►  uclip daemon (macOS)
        │
        │  Direct HTTP + live SSE (/v1/ios/latest.json, /v1/ios/push, /v1/ios/stream)
        ▼
   iOS (UClipIOS + UClipKeyboard)  — Direct iOS ↔ Linux, no Mac bridge required!
```

1. **Direct iOS ↔ Linux (No Mac Required)** — [`ios/UClipIOS/`](ios/UClipIOS/):
   - **Custom Keyboard Extension (`UClipKeyboard`)** with `RequestsOpenAccess = YES` and live SSE updates (`/v1/ios/stream`):
     - **Linux → iOS**: Switch to `uclip` keyboard (🌐) → 1-tap **"Paste from `<host>`"** inserts text straight into any app and auto-switches back to Apple's keyboard.
     - **iOS → Linux**: Opening `uclip` keyboard auto-pushes new iPhone clipboard text straight to Linux (or tap **Send iPhone Clipboard → Linux**).
   - **Companion SwiftUI App + App Intents**: Auto-pull on open, `PasteButton` (no iOS paste prompt), and native Action Button / Back Tap intents (`Pull from Linux`, `Send to Linux`).
   - **Zero-Xcode Web UI**: Open `http://<linux-tailscale-ip>:8377/` in Safari on iPhone.
   - See [`ios/README.md`](ios/README.md) for XcodeGen setup.

2. **Linux ↔ macOS (Zero Extra Steps)**:
   - Copy text on Linux → immediately available on macOS `NSPasteboard.general` (and if Handoff is enabled, Apple Universal Clipboard also picks it up).
   - Copy text on macOS → immediately pushed to Linux Wayland/X11 clipboard.

---

## Quick Start

### 1. Linux (Wayland / X11)
```bash
./scripts/install-linux.sh
uclip status
```

### 2. iOS (Direct to Linux over Tailscale)
See [`ios/README.md`](ios/README.md) to build `UClipIOS` + `UClipKeyboard` via XcodeGen, or open `http://<linux-tailscale-ip>:8377/` in Safari on iPhone to test immediately.

### 3. macOS (Optional peer)
```bash
./scripts/install-macos.sh
uclip status
```

### 4. Optional: Self-Hosted Zero-Knowledge E2EE Relay
```bash
# On relay server:
./scripts/install-relay.sh :8377

# Generate shared secret once:
uclip keygen

# On Linux / macOS:
uclip up --mode hybrid --relay http://<relay-host>:8377 --secret <secret>
```

---

## CLI Reference

```bash
uclip up            # Run clipboard sync daemon (text-only by default; add --images / --files later)
uclip status        # Show daemon status, connected peers, sync counts, and iOS URL
uclip peers         # List Tailscale peers
uclip doctor        # Diagnose clipboard backend and Tailscale connectivity
uclip copy "hello"  # Write text to clipboard (syncs immediately)
uclip paste         # Print current clipboard
uclip keygen        # Generate 256-bit E2EE secret
uclip relay         # Start standalone E2EE relay server
```
