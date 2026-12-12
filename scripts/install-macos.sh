#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_BIN="${HOME}/.local/bin/uclip"
PLIST_DIR="${HOME}/Library/LaunchAgents"
PLIST_FILE="${PLIST_DIR}/dev.narasaka.uclip.plist"
LOG_DIR="${HOME}/Library/Logs/uclip"
ARCH="$(uname -m)"

mkdir -p "$(dirname "${INSTALL_BIN}")" "${PLIST_DIR}" "${LOG_DIR}"

if command -v go >/dev/null 2>&1 && command -v clang >/dev/null 2>&1; then
  echo "==> Building native macOS AppKit + Universal Clipboard binary (cgo)..."
  cd "${REPO_DIR}"
  CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o "${INSTALL_BIN}" ./cmd/uclip
else
  echo "==> Go/Xcode CLT not found; installing prebuilt zero-dependency macOS binary..."
  if [ "${ARCH}" = "arm64" ] && [ -f "${REPO_DIR}/dist/uclip-darwin-arm64" ]; then
    cp "${REPO_DIR}/dist/uclip-darwin-arm64" "${INSTALL_BIN}"
  elif [ -f "${REPO_DIR}/dist/uclip-darwin-amd64" ]; then
    cp "${REPO_DIR}/dist/uclip-darwin-amd64" "${INSTALL_BIN}"
  else
    echo "ERROR: Install Go + Xcode CLT (xcode-select --install) or build dist/uclip-darwin-* first." >&2
    exit 1
  fi
fi
chmod +x "${INSTALL_BIN}"

# LimitLoadToSessionType=Aqua ensures full access to NSPasteboard.general and Apple Universal Clipboard (iOS Continuity).
cat > "${PLIST_FILE}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>dev.narasaka.uclip</string>
    <key>ProgramArguments</key>
    <array>
        <string>${INSTALL_BIN}</string>
        <string>up</string>
    </array>
    <key>LimitLoadToSessionType</key>
    <string>Aqua</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/Applications/Tailscale.app/Contents/MacOS</string>
    </dict>
    <key>StandardOutPath</key>
    <string>${LOG_DIR}/uclip.log</string>
    <key>StandardErrorPath</key>
    <string>${LOG_DIR}/uclip.err.log</string>
</dict>
</plist>
EOF

echo "==> Loading macOS LaunchAgent..."
UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}" "${PLIST_FILE}" 2>/dev/null || true
launchctl bootstrap "gui/${UID_NUM}" "${PLIST_FILE}"
launchctl kickstart -k "gui/${UID_NUM}/dev.narasaka.uclip"

echo ""
echo "==> Done! Your Mac is now syncing Linux <-> macOS <-> iOS (via Apple Universal Clipboard)."
echo "    Check status: ${INSTALL_BIN} status"
echo "    Logs:         tail -f ${LOG_DIR}/uclip.log"
