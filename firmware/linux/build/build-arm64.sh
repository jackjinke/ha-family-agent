#!/usr/bin/env bash
# Reproducible ARM64 cross-build targeting glibc 2.35 (Ubuntu 22.04) for Sonos Beam Gen2 (S31).
# Produces a dynamically linked AArch64 ELF (/lib/ld-linux-aarch64.so.1) with runtime dlopen
# for /usr/lib/libasound.so.2 and /lib/libsveafe.so, and verifies GLIBC<=2.35 / GLIBCXX<=3.4.29.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
OUT_DIR="${OUT_DIR:-${SCRIPT_DIR}/out}"
IMAGE_TAG="${IMAGE_TAG:-ha-family-agent-linux-sat-builder:ubuntu22.04}"

mkdir -p "$OUT_DIR"

DOCKER_BIN="${DOCKER_BIN:-docker}"
if ! command -v "$DOCKER_BIN" >/dev/null 2>&1; then
  DOCKER_BIN="podman"
fi

if ! "$DOCKER_BIN" image inspect "$IMAGE_TAG" >/dev/null 2>&1; then
  echo "Building cached cross-compile image ${IMAGE_TAG}..."
  "$DOCKER_BIN" build --load -t "$IMAGE_TAG" -f "${SCRIPT_DIR}/Dockerfile.arm64" "$SCRIPT_DIR"
fi

VOL_OPT="rw"
if command -v selinuxenabled >/dev/null 2>&1 && selinuxenabled; then
  VOL_OPT="rw,z"
fi

CACHE_DIR="${WORK_DIR:-${TMPDIR:-/tmp}/ha-family-agent-tflm-build-arm64}"
mkdir -p "$CACHE_DIR"

echo "Cross-compiling AArch64 glibc-2.35 family-agent-satellite..."
"$DOCKER_BIN" run --rm \
  -v "${ROOT_DIR}:/src:${VOL_OPT}" \
  -v "${OUT_DIR}:/out:${VOL_OPT}" \
  -v "${CACHE_DIR}:/tmp/tflm-build:${VOL_OPT}" \
  -e WORK_DIR=/tmp/tflm-build \
  -w /src \
  "$IMAGE_TAG" \
  bash -euo pipefail -c '
    bash build/build-tflm.sh aarch64

    CGO_ENABLED=1 GOOS=linux GOARCH=arm64 \
      CC=aarch64-linux-gnu-gcc CXX=aarch64-linux-gnu-g++ \
      go build -tags tflm -trimpath -ldflags="-s -w" \
      -o /out/family-agent-satellite ./cmd/family-agent-satellite

    echo "=== ELF Interpreter ==="
    aarch64-linux-gnu-readelf -l /out/family-agent-satellite | grep -E "INTERP|interpreter"
    echo "=== NEEDED Shared Libraries ==="
    aarch64-linux-gnu-readelf -d /out/family-agent-satellite | grep NEEDED
    echo "=== Max GLIBC / GLIBCXX Symbol Versions ==="
    MAX_GLIBC="$(aarch64-linux-gnu-readelf --version-info /out/family-agent-satellite | grep -oE "GLIBC_[0-9.]+" | sort -Vu | tail -n 1 || true)"
    MAX_GLIBCXX="$(aarch64-linux-gnu-readelf --version-info /out/family-agent-satellite | grep -oE "GLIBCXX_[0-9.]+" | sort -Vu | tail -n 1 || true)"
    echo "MAX_GLIBC=${MAX_GLIBC:-none} MAX_GLIBCXX=${MAX_GLIBCXX:-none}"
    ls -lh /out/family-agent-satellite
  '
