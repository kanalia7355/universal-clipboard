#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_BIN="${HOME}/.local/bin/uclip"
SERVICE_DIR="${HOME}/.config/systemd/user"
SERVICE_FILE="${SERVICE_DIR}/uclip.service"

mkdir -p "$(dirname "${INSTALL_BIN}")" "${SERVICE_DIR}"

echo "==> Building uclip for Linux..."
cd "${REPO_DIR}"
go build -trimpath -ldflags="-s -w" -o "${INSTALL_BIN}.tmp" ./cmd/uclip
chmod +x "${INSTALL_BIN}.tmp"
mv -f "${INSTALL_BIN}.tmp" "${INSTALL_BIN}"

# Capture current graphical session env vars so wl-paste/wl-copy work reliably under systemd --user
ENV_LINES=""
if [ -n "${WAYLAND_DISPLAY:-}" ]; then
  ENV_LINES="${ENV_LINES}Environment=WAYLAND_DISPLAY=${WAYLAND_DISPLAY}\n"
fi
if [ -n "${DISPLAY:-}" ]; then
  ENV_LINES="${ENV_LINES}Environment=DISPLAY=${DISPLAY}\n"
fi
if [ -n "${XDG_RUNTIME_DIR:-}" ]; then
  ENV_LINES="${ENV_LINES}Environment=XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR}\n"
fi

cat > "${SERVICE_FILE}" <<EOF
[Unit]
Description=uclip — Universal Clipboard Sync Daemon
After=graphical-session.target network-online.target
PartOf=graphical-session.target

[Service]
Type=simple
ExecStart=${INSTALL_BIN} up
Restart=always
RestartSec=2
$(printf "%b" "${ENV_LINES}")
[Install]
WantedBy=default.target
EOF

echo "==> Enabling and restarting systemd user service..."
systemctl --user daemon-reload
systemctl --user enable uclip.service
systemctl --user restart uclip.service
sleep 1
systemctl --user --no-pager status uclip.service || true

echo ""
echo "==> Done! Check status anytime with: uclip status"
