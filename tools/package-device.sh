#!/bin/bash
# Build the device runtime bundle: violoop-device-<version>.tar.gz
#
#   tools/package-device.sh <version> <out-dir> [--native <dir>] [--no-wheels]
#
# Contents (unpacked to /opt/violoop/releases/<version> on the device):
#   VERSION  manifest.json  requirements.txt  install.sh  native-build.sh
#   src/violoop/   ui/   os-overlay/   wheels/ (aarch64, cp311)   native/bin/ (optional)
set -euo pipefail
VER="${1:?version}"; OUT="$(realpath -m "${2:?out dir}")"; shift 2
NATIVE=""; WHEELS=1
while [ $# -gt 0 ]; do
  case "$1" in
    --native) NATIVE="$(realpath "$2")"; shift 2 ;;
    --no-wheels) WHEELS=0; shift ;;
    *) echo "unknown option $1"; exit 2 ;;
  esac
done
[[ "$VER" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "version must be semver"; exit 2; }
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
STAGE="$(mktemp -d)"
trap 'rm -rf -- "${STAGE:?}"' EXIT

mkdir -p "$STAGE/src" "$OUT"
rsync -a --exclude '__pycache__' --exclude '*.pyc' "$ROOT/device/violoop" "$STAGE/src/"
rsync -a "$ROOT/device/ui" "$STAGE/"
rsync -a "$ROOT/os/overlay/" "$STAGE/os-overlay/"
cp "$ROOT/device/packaging/install.sh" "$ROOT/device/packaging/native-build.sh" "$ROOT/device/packaging/requirements.txt" "$STAGE/"
echo "$VER" > "$STAGE/VERSION"
[ -f "$ROOT/device/packaging/apt-packages.txt" ] && cp "$ROOT/device/packaging/apt-packages.txt" "$STAGE/"

if [ "$WHEELS" = 1 ]; then
  # Debian 12 on the device: CPython 3.11, aarch64, glibc 2.36
  python3 -m pip download -q -r "$STAGE/requirements.txt" -d "$STAGE/wheels" \
    --only-binary=:all: --implementation cp --python-version 3.11 \
    --platform manylinux_2_17_aarch64 --platform manylinux2014_aarch64 \
    --platform manylinux_2_28_aarch64 --platform any
fi
if [ -n "$NATIVE" ]; then
  mkdir -p "$STAGE/native"
  rsync -a "$NATIVE/" "$STAGE/native/"
fi

GIT=$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)
cat > "$STAGE/manifest.json" <<JSON
{"version": "$VER", "git": "$GIT", "built": "$(date -u +%FT%TZ)",
 "native": $([ -n "$NATIVE" ] && echo true || echo false), "wheels": $([ "$WHEELS" = 1 ] && echo true || echo false)}
JSON

chmod +x "$STAGE/install.sh" "$STAGE/native-build.sh"
tar --owner=0 --group=0 -C "$STAGE" -czf "$OUT/violoop-device-$VER.tar.gz" .
echo "$OUT/violoop-device-$VER.tar.gz ($(du -h "$OUT/violoop-device-$VER.tar.gz" | cut -f1))"
