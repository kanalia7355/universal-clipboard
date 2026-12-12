# Legacy iPhone app and keyboard

**For native Copy and Paste, follow the [Linux and iPhone setup](../README.md#linux-and-iphone-setup).** Both services run on Linux. You can skip Xcode, signing, and the custom keyboard. If you already installed the app, you can remove it after pairing and testing both directions.

The source in this directory is retained for manual transfers over Tailscale.

<details>
<summary>Build and use the optional legacy app</summary>

## How the Custom Keyboard (`UClipKeyboard`) Flow Works

`UClipKeyboard` runs in the foreground inside any iOS app while typing:

- **Linux → iOS**:
  1. Copy text on Linux (`Ctrl+C`).
  2. In any iOS app, tap the 🌐 key to switch to **uclip**.
  3. The live SSE card immediately shows what you copied on Linux (and updates in real time if you copy again).
  4. Tap the **Paste from `<linux-host>`** card → text is inserted straight into the text box via `textDocumentProxy.insertText(...)` and automatically switches back to your normal Apple keyboard.
- **iOS → Linux**:
  1. Copy text anywhere on iPhone.
  2. When you open **uclip** keyboard (with *Auto-send on open* enabled), it automatically pushes any new iOS clipboard text straight to Linux over Tailscale — or tap **Send iPhone Clipboard → Linux**.
  3. Press `Ctrl+V` on Linux.

*(Optional: you can also bind the app's built-in `Pull from Linux` / `Send to Linux` App Intents to the Action Button or Back Tap if you want to sync without opening any keyboard.)*

---

## Build & Install on iPhone (via Xcode)

On any Mac with Xcode installed:
```bash
cd ios/UClipIOS
brew install xcodegen   # once
xcodegen generate
open UClipIOS.xcodeproj
```
1. In Xcode, select your **Team** under **Signing & Capabilities** for both the `UClipIOS` and `UClipKeyboard` targets (update the bundle ID prefix / App Group ID if needed so both targets share the same App Group).
2. Run `UClipIOS` onto your iPhone.
3. Open **uclip** once on your iPhone and verify the Linux Tailscale URL (`http://<linux-tailscale-ip>:8377`).
4. Enable the custom keyboard:
   - **Settings → General → Keyboard → Keyboards → Add New Keyboard… → uclip**
   - Tap **uclip** → turn ON **Allow Full Access** (required for Tailscale networking + clipboard access).
   - *(Recommended)* **Settings → Apps → uclip → Paste from Other Apps → Allow** (removes the iOS paste confirmation banner).

---

## Zero-Xcode Quick Test (Safari Web UI)

Before building in Xcode, you can test direct iOS ↔ Linux sync immediately by opening `http://<linux-tailscale-ip>:8377/` in Safari on your iPhone (with Tailscale connected).

</details>
