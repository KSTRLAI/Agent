#!/bin/bash
# Write SHA256SUMS for every file in a release directory and sign it.
#
#   RELEASE_SIGNING_KEY="$(cat key.pem)" tools/sign-release.sh <dir>
#   tools/sign-release.sh <dir> <key.pem>
#
# Produces <dir>/SHA256SUMS and <dir>/SHA256SUMS.sig (DER ECDSA-SHA256), which the
# device (violoop/updater.py) and the Windows app (Updater.cs) verify with the public key.
set -euo pipefail
DIR="${1:?release dir}"
KEYFILE="${2:-}"
TMPKEY=""
if [ -z "$KEYFILE" ]; then
  [ -n "${RELEASE_SIGNING_KEY:-}" ] || { echo "set RELEASE_SIGNING_KEY or pass a key file"; exit 2; }
  TMPKEY="$(mktemp)"; chmod 600 "$TMPKEY"
  printf '%s\n' "$RELEASE_SIGNING_KEY" > "$TMPKEY"
  KEYFILE="$TMPKEY"
fi
cleanup() { if [ -n "$TMPKEY" ]; then shred -u "$TMPKEY" 2>/dev/null || rm -f -- "${TMPKEY:?}"; fi; }
trap cleanup EXIT

cd "$DIR"
find . -maxdepth 1 -type f ! -name 'SHA256SUMS*' -printf '%f\n' | sort | xargs -r sha256sum > SHA256SUMS
openssl dgst -sha256 -sign "$KEYFILE" -out SHA256SUMS.sig SHA256SUMS
# self-check: the signature verifies with the matching public key
PUB="$(mktemp)"
openssl ec -in "$KEYFILE" -pubout -out "$PUB" 2>/dev/null
openssl dgst -sha256 -verify "$PUB" -signature SHA256SUMS.sig SHA256SUMS
rm -f -- "${PUB:?}"
echo "signed:"; cat SHA256SUMS
