#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
dest="$HOME/.local/share/uclip/iphone"
units="$HOME/.config/systemd/user"
wifi=""
pair=true
for arg in "$@"; do
  case "$arg" in
    --wifi) wifi=--wifi ;;
    --reuse) pair=false ;;
    *) echo "Usage: $0 [--wifi] [--reuse]" >&2; exit 2 ;;
  esac
done

systemctl --user is-active --quiet uclip.service || {
  echo "Install and start UClip first with ./scripts/install-linux.sh" >&2
  exit 1
}
mkdir -p "$dest" "$units"
if [[ ! -x "$dest/venv/bin/python" ]]; then
  uv venv --python 3.13 "$dest/venv"
fi
uv pip install --quiet --python "$dest/venv/bin/python" -r iphone/requirements.txt
if "$pair"; then
  "$dest/venv/bin/python" iphone/bridge.py --pair ${wifi}
elif [[ ! -s "${XDG_CONFIG_HOME:-$HOME/.config}/uclip/iphone.udid" ]]; then
  echo "No previous pairing. Connect the iPhone by USB and omit --reuse." >&2
  exit 1
fi
install -m 644 iphone/bridge.py "$dest/bridge.py"
cat > "$units/uclip-iphone.service" <<EOF
[Unit]
Description=UClip native iPhone text sync
After=uclip.service network-online.target
Wants=uclip.service
PartOf=uclip.service graphical-session.target

[Service]
ExecStart=%h/.local/share/uclip/iphone/venv/bin/python %h/.local/share/uclip/iphone/bridge.py ${wifi}
Restart=always
RestartSec=3
TimeoutStopSec=5
UMask=0077

[Install]
WantedBy=default.target
EOF
systemctl --user daemon-reload
systemctl --user enable uclip-iphone.service
systemctl --user restart uclip-iphone.service
echo "Follow connection status with journalctl --user -u uclip-iphone -f"
