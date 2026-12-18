#!/usr/bin/env bash
# Install the SRT edge agent on a Raspberry Pi 5 / Intel N100 box (Debian 12 / Raspberry Pi OS / Ubuntu 24.04).
#   sudo ./edge/install.sh [example-config-name]      e.g. sudo ./edge/install.sh zcam-sender
# Builds libsrt 1.5.7 with socket groups (needed for multi-WAN), builds srt-edge, installs a systemd unit
# and starts it. srt-edge serves a local setup & status page on :8080 even before the config is edited.
set -euo pipefail
cd "$(dirname "$0")/.."
EXAMPLE="${1:-zcam-sender}"
[ "$(id -u)" = 0 ] || { echo "run with sudo"; exit 1; }
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -y -q --no-install-recommends ffmpeg iproute2 ca-certificates curl git build-essential pkg-config
if ! command -v go >/dev/null || ! go version | grep -qE 'go1\.(2[3-9]|[3-9][0-9])'; then
  ARCH=$(dpkg --print-architecture); GOV=1.24.6
  curl -fsSL "https://go.dev/dl/go${GOV}.linux-${ARCH}.tar.gz" | tar -C /usr/local -xz
  export PATH=/usr/local/go/bin:$PATH
fi
bash scripts/build-libsrt.sh
CGO_ENABLED=1 go build -trimpath -ldflags "-s -w" -o /usr/local/bin/srt-edge ./edge
install -m 0755 edge/multiwan-routing.sh /usr/local/sbin/srt-edge-routing
id srt-edge >/dev/null 2>&1 || useradd -r -s /usr/sbin/nologin -G video,audio,render srt-edge 2>/dev/null || useradd -r -s /usr/sbin/nologin srt-edge
mkdir -p /etc/srt-edge
# The service runs as srt-edge and the local web UI saves /etc/srt-edge/config.json,
# so the directory and file must be writable by that user.
chown srt-edge:srt-edge /etc/srt-edge
chmod 0750 /etc/srt-edge
if [ ! -f /etc/srt-edge/config.json ]; then
  install -m 0640 -g srt-edge "edge/examples/${EXAMPLE}.json" /etc/srt-edge/config.json
  echo "edit /etc/srt-edge/config.json (relay host, token, stream, passphrase)"
fi
[ -f /etc/srt-edge/config.json ] && chown srt-edge:srt-edge /etc/srt-edge/config.json && chmod 0600 /etc/srt-edge/config.json
# Local setup & status web UI (http://<edge-ip>:8080)
WEBDIR=/opt/srt-relay/edge/web
if [ -f edge/web/index.html ]; then
  install -d -m 0755 "$WEBDIR"
  [ "$(readlink -f edge/web)" = "$(readlink -f "$WEBDIR")" ] || cp -a edge/web/. "$WEBDIR/"
fi
install -m 0644 edge/systemd/srt-edge.service /etc/systemd/system/srt-edge.service
install -m 0644 edge/systemd/srt-edge-routing.service /etc/systemd/system/srt-edge-routing.service
[ -f /etc/srt-edge/routing.env ] || install -m 0644 edge/systemd/routing.env.example /etc/srt-edge/routing.env
cat > /etc/sysctl.d/90-srt.conf <<'EOF'
net.core.rmem_max = 33554432
net.core.wmem_max = 33554432
net.core.rmem_default = 4194304
net.core.wmem_default = 4194304
EOF
sysctl --system >/dev/null
systemctl daemon-reload
systemctl enable srt-edge.service
echo "installed. multi-WAN: edit /etc/srt-edge/routing.env, then: systemctl enable --now srt-edge-routing"
systemctl restart srt-edge.service || true
IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo "setup & status page: http://${IP:-<edge-ip>}:8080/  (works before the config is filled in)"
echo "logs: journalctl -fu srt-edge"
