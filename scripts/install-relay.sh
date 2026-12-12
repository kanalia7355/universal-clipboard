#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_BIN="${HOME}/.local/bin/uclip"
SERVICE_DIR="${HOME}/.config/systemd/user"
SERVICE_FILE="${SERVICE_DIR}/uclip-relay.service"
LISTEN="${1:-:8377}"

mkdir -p "$(dirname "${INSTALL_BIN}")" "${SERVICE_DIR}"

echo "==> Building uclip..."
cd "${REPO_DIR}"
go build -trimpath -ldflags="-s -w" -o "${INSTALL_BIN}" ./cmd/uclip
chmod +x "${INSTALL_BIN}"

cat > "${SERVICE_FILE}" <<EOF
[Unit]
Description=uclip — Zero-Knowledge E2EE Clipboard Relay
After=network-online.target

[Service]
Type=simple
ExecStart=${INSTALL_BIN} relay --listen ${LISTEN}
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
EOF

systemctl --user daemon-reload
systemctl --user enable --now uclip-relay.service
systemctl --user --no-pager status uclip-relay.service || true
