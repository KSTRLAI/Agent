#!/bin/bash
# Build llama.cpp (llama-server) and whisper.cpp (whisper-server) for the RK3588 (aarch64).
# Used three ways:
#   * CI: inside an arm64 debian:bookworm container (glibc must match the device image)
#   * on the device itself by violoop-firstboot if the bundle shipped without binaries
#   * by hand: ./native-build.sh /opt/violoop/current/native
# Optional: VULKAN=1 builds llama.cpp with the Vulkan backend for the Mali-G610.
set -euo pipefail
DEST="$(realpath -m "${1:?usage: native-build.sh <dest-dir>}")"
LLAMA_REF=${LLAMA_REF:-b13358}
WHISPER_REF=${WHISPER_REF:-v1.9.6}
JOBS=${JOBS:-$(nproc)}
WORK=$(mktemp -d)
trap 'rm -rf -- "${WORK:?}"' EXIT

if ! command -v cmake >/dev/null || ! command -v g++ >/dev/null || ! command -v git >/dev/null; then
  apt-get update && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates libcurl4-openssl-dev
fi

# Cortex-A76 + A55 share armv8.2-a+dotprod+fp16; this binary runs on all 8 cores.
ARCH_FLAGS="-mcpu=cortex-a76.cortex-a55+crypto"
common=(-DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DGGML_NATIVE=OFF
        "-DCMAKE_C_FLAGS=$ARCH_FLAGS" "-DCMAKE_CXX_FLAGS=$ARCH_FLAGS")

git clone --depth 1 --branch "$LLAMA_REF" https://github.com/ggml-org/llama.cpp "$WORK/llama.cpp"
vk=()
[ "${VULKAN:-0}" = 1 ] && vk=(-DGGML_VULKAN=ON)
cmake -S "$WORK/llama.cpp" -B "$WORK/llama.cpp/build" "${common[@]}" "${vk[@]}" \
  -DLLAMA_CURL=OFF -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_SERVER=ON
cmake --build "$WORK/llama.cpp/build" --target llama-server -j "$JOBS"

git clone --depth 1 --branch "$WHISPER_REF" https://github.com/ggml-org/whisper.cpp "$WORK/whisper.cpp"
cmake -S "$WORK/whisper.cpp" -B "$WORK/whisper.cpp/build" "${common[@]}" \
  -DWHISPER_BUILD_TESTS=OFF -DWHISPER_BUILD_EXAMPLES=ON -DWHISPER_BUILD_SERVER=ON
cmake --build "$WORK/whisper.cpp/build" --target whisper-server -j "$JOBS"

mkdir -p "$DEST/bin"
install -m 0755 "$WORK/llama.cpp/build/bin/llama-server" "$DEST/bin/"
install -m 0755 "$WORK/whisper.cpp/build/bin/whisper-server" "$DEST/bin/"
printf 'llama.cpp %s\nwhisper.cpp %s\nvulkan %s\n' "$LLAMA_REF" "$WHISPER_REF" "${VULKAN:-0}" > "$DEST/VERSIONS"
"$DEST/bin/llama-server" --version || true
echo "native binaries in $DEST"
