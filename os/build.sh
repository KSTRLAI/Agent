#!/bin/bash
# Build a flashable Violoop OS image for the Orange Pi 5 Plus.
#
#   os/build.sh [--version X.Y.Z] [--native <dir>] [--with-models]
#
# Host: x86_64 or arm64 Ubuntu 22.04/24.04 (or Docker; Armbian re-execs itself in a
# container if needed), ~50 GB free disk, sudo. First run takes 1–2 h.
# Output: os/output/violoop-os-<version>-orangepi5plus.img.xz (+ .sha256)
#
# --native <dir>  prebuilt llama-server/whisper-server (device/packaging/native-build.sh,
#                 done for you by the os-image GitHub workflow). Without it the device
#                 compiles them on first boot (~15 min).
# --with-models   bake gemma-3-4b + whisper-base into the image (+3.4 GB) so the device
#                 works without ever going online.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/.." && pwd)"
ARMBIAN_REF=${ARMBIAN_REF:-v26.5.1}
VERSION=""; NATIVE=""; MODELS=0
while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --native) NATIVE="$2"; shift 2 ;;
    --with-models) MODELS=1; shift ;;
    *) echo "unknown option $1"; exit 2 ;;
  esac
done
VERSION=${VERSION:-$(git -C "$ROOT" describe --tags --match 'device-v*' --abbrev=0 2>/dev/null | sed 's/^device-v//' || true)}
VERSION=${VERSION:-0.1.0}

CACHE="$HERE/cache"; OUT="$HERE/output"
mkdir -p "$CACHE" "$OUT"

PUBKEY="$HERE/userpatches/overlay/update-pubkey.pem"
[ -f "$PUBKEY" ] || { echo "missing $PUBKEY: run tools/gen-signing-key.sh and copy the public key there"; exit 1; }

# 1. Armbian build framework (pinned)
if [ ! -d "$CACHE/armbian-build/.git" ]; then
  git clone --depth 1 --branch "$ARMBIAN_REF" https://github.com/armbian/build "$CACHE/armbian-build"
fi
AB="$CACHE/armbian-build"

# 2. userpatches: config, customize hook, and the files it installs
mkdir -p "$AB/userpatches/overlay"
cp "$HERE/userpatches/config-violoop.conf" "$AB/userpatches/"
cp "$HERE/userpatches/customize-image.sh" "$AB/userpatches/"
find "$AB/userpatches/overlay" -mindepth 1 -maxdepth 1 -name 'violoop-device-*.tar.gz' -delete
cp "$PUBKEY" "$AB/userpatches/overlay/update-pubkey.pem"
args=("$VERSION" "$AB/userpatches/overlay")
[ -n "$NATIVE" ] && args+=(--native "$NATIVE")
"$ROOT/tools/package-device.sh" "${args[@]}"

if [ "$MODELS" = 1 ]; then
  mkdir -p "$AB/userpatches/overlay/models"
  grep -v '^#' "$ROOT/os/overlay/usr/share/violoop/models/catalog.tsv" |
    awk -F'\t' '$1=="gemma3-4b" || $1=="whisper-base"' |
    while IFS=$'\t' read -r _n _k file url sha _b; do
      f="$AB/userpatches/overlay/models/$file"
      if ! echo "$sha  $f" | sha256sum -c --status 2>/dev/null; then
        curl -fL --retry 5 -C - -o "$f" "$url"
        echo "$sha  $f" | sha256sum -c
      fi
    done
fi

# 3. build
(cd "$AB" && ./compile.sh violoop)

# 4. collect
IMG=$(ls -t "$AB"/output/images/*Orangepi5-plus*.img.xz 2>/dev/null | head -n1 || true)
[ -n "$IMG" ] || { echo "no image produced; see $AB/output/logs"; exit 1; }
DEST="$OUT/violoop-os-$VERSION-orangepi5plus.img.xz"
cp "$IMG" "$DEST"
(cd "$OUT" && sha256sum "$(basename "$DEST")" > "$(basename "$DEST").sha256")
echo
echo "Image: $DEST"
echo "Flash: see docs/SETUP-ORANGEPI.md (balenaEtcher, or: xzcat $DEST | sudo dd of=/dev/sdX bs=4M conv=fsync status=progress)"
