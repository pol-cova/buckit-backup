#!/bin/sh
set -eu

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  MINGW*|MSYS*|CYGWIN*) os=windows ;;
  *) printf '%s\n' 'Buckit supports Linux, macOS and Windows.' >&2; exit 1 ;;
esac
machine=$(uname -m)
if [ "$os" = windows ]; then
  machine=${PROCESSOR_ARCHITEW6432:-${PROCESSOR_ARCHITECTURE:-"$machine"}}
fi
case "$machine" in
  x86_64|amd64|AMD64) arch=amd64 ;;
  aarch64|arm64|ARM64) arch=arm64 ;;
  *) printf '%s\n' 'Buckit supports amd64 and arm64.' >&2; exit 1 ;;
esac

name=buckit
if [ "$os" = windows ]; then name=buckit.exe; fi
asset="buckit_${os}_${arch}"
if [ "$os" = windows ]; then asset="$asset.exe"; fi

version=${BUCKIT_VERSION:-latest}
base=https://github.com/pol-cova/buckit-backup/releases
case "$version" in
  *[!0-9A-Za-z.+-]*) printf '%s\n' 'Invalid BUCKIT_VERSION.' >&2; exit 1 ;;
  latest) base="$base/latest/download" ;;
  v[0-9]*) base="$base/download/$version" ;;
  *) printf '%s\n' 'Set BUCKIT_VERSION to a release tag such as v0.1.0.' >&2; exit 1 ;;
esac

dst=${BUCKIT_BIN_DIR:-"$HOME/.local/bin"}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT HUP INT TERM
curl -fsSL "$base/$asset" -o "$work/$asset"
curl -fsSL "$base/checksums.txt" -o "$work/checksums.txt"
expected=$(awk -v file="$asset" '$2 == file {print $1}' "$work/checksums.txt")
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$work/$asset" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  actual=$(shasum -a 256 "$work/$asset" | awk '{print $1}')
else
  printf '%s\n' 'Install sha256sum or shasum to verify Buckit.' >&2
  exit 1
fi
if [ -z "$expected" ] || [ "$actual" != "$expected" ]; then
  printf '%s\n' 'Buckit release checksum mismatch; nothing was installed.' >&2
  exit 1
fi
mkdir -p "$dst"
install -m 0755 "$work/$asset" "$dst/$name"
printf 'Installed %s\n' "$dst/$name"
case ":$PATH:" in
  *":$dst:"*) ;;
  *) printf 'Add %s to PATH, then run buckit init.\n' "$dst" ;;
esac
