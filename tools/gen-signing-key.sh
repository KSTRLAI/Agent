#!/bin/bash
# Create the release signing key pair (ECDSA P-256). Run ONCE, on a trusted machine.
#
#   tools/gen-signing-key.sh [out-dir]
#
# Then:
#   1. GitHub repo -> Settings -> Secrets and variables -> Actions -> New secret
#      RELEASE_SIGNING_KEY = contents of release-signing.key.pem
#   2. CI derives the PUBLIC key from that secret for releases. For local builds, place it:
#      cp release-signing.pub.pem os/userpatches/overlay/update-pubkey.pem
#      cp release-signing.pub.pem windows/src/VioloopNotch/Assets/update-pubkey.pem
#   3. Keep the private key offline (password manager / hardware token). Never commit it.
set -euo pipefail
OUT="${1:-.}"
umask 077
openssl ecparam -name prime256v1 -genkey -noout -out "$OUT/release-signing.key.pem"
openssl ec -in "$OUT/release-signing.key.pem" -pubout -out "$OUT/release-signing.pub.pem" 2>/dev/null
echo "private: $OUT/release-signing.key.pem   (GitHub secret RELEASE_SIGNING_KEY)"
echo "public:  $OUT/release-signing.pub.pem   (commit to the repo, see header)"
