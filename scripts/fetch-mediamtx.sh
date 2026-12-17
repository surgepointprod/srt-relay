#!/usr/bin/env bash
# Download MediaMTX (RTSP server used as the mock Z CAM in tests/e2e) into tests/e2e/.bin/.
set -euo pipefail
VER="${1:-v1.22.1}"
cd "$(dirname "$0")/../tests/e2e"
mkdir -p .bin
case "$(uname -m)" in x86_64) A=amd64;; aarch64|arm64) A=arm64;; armv7l) A=armv7;; *) echo "unsupported arch"; exit 1;; esac
curl -fsSL "https://github.com/bluenviron/mediamtx/releases/download/${VER}/mediamtx_${VER}_linux_${A}.tar.gz" | tar -xz -C .bin mediamtx
echo "tests/e2e/.bin/mediamtx $VER"
