#!/usr/bin/env bash
# Builds the pinned llama.cpp release for machines without a prebuilt engine,
# such as AMD ROCm or Intel Macs. Extra arguments go to CMake:
#
#   scripts/build-engine.sh -DGGML_HIP=ON
#
# Needs git, cmake and a C++ compiler. Installs into $CORRAL_HOME/engine, where
# corral finds it.
set -euo pipefail
cd "$(dirname "$0")/.."
release=$(sed -n 's/^const Release = "\(.*\)".*/\1/p' internal/engine/install.go)
[ -n "$release" ] || { echo "cannot read the engine release" >&2; exit 1; }
dest="${CORRAL_HOME:-$HOME/.corral}/engine/$release"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

git clone --depth 1 --branch "$release" https://github.com/ggml-org/llama.cpp "$work/src"
cmake -S "$work/src" -B "$work/build" -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
  -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF "$@"
cmake --build "$work/build" --config Release -j "$(getconf _NPROCESSORS_ONLN)" --target llama-server llama-quantize
mkdir -p "$dest"
cp "$work"/build/bin/llama-server "$work"/build/bin/llama-quantize "$dest/"
echo "installed $dest/llama-server"
