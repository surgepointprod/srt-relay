#!/usr/bin/env bash
# Build libsrt from source with socket groups (ENABLE_BONDING=ON) enabled.
# Distro packages (Debian/Ubuntu libsrt1.5-*) are built WITHOUT bonding, so
# srt_create_group() and SRTO_GROUPCONNECT fail on them.
#   usage: sudo scripts/build-libsrt.sh [version] [prefix]
set -euo pipefail
VER="${1:-${SRT_VERSION:-v1.5.7}}"
PREFIX="${2:-/usr/local}"
JOBS="$(nproc 2>/dev/null || echo 2)"
if [ -f "$PREFIX/share/srt-bonding" ] && [ "$(cat "$PREFIX/share/srt-bonding")" = "$VER" ]; then
  echo "libsrt $VER with bonding already installed in $PREFIX"; exit 0
fi
if command -v apt-get >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -q
  apt-get install -y -q --no-install-recommends build-essential cmake git ca-certificates libssl-dev tclsh pkg-config
fi
SRC="$(mktemp -d)"
trap 'rm -rf "$SRC"' EXIT
git clone --depth 1 --branch "$VER" https://github.com/Haivision/srt.git "$SRC/srt"
cmake -S "$SRC/srt" -B "$SRC/build" \
  -DCMAKE_BUILD_TYPE=Release \
  -DCMAKE_INSTALL_PREFIX="$PREFIX" \
  -DENABLE_BONDING=ON \
  -DENABLE_ENCRYPTION=ON -DUSE_ENCLIB=openssl \
  -DENABLE_APPS=ON -DENABLE_STATIC=OFF -DENABLE_SHARED=ON
cmake --build "$SRC/build" -j "$JOBS"
cmake --install "$SRC/build"
mkdir -p "$PREFIX/share" && echo "$VER" > "$PREFIX/share/srt-bonding"
ldconfig 2>/dev/null || true
echo "installed libsrt $VER (bonding on) to $PREFIX"
