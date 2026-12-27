#!/usr/bin/env bash
# Builds static libwake_tflm.a (esp-micro-speech-features + tensorflow/tflite-micro + wake_tflm.cpp)
# for either the host architecture (amd64) or cross-compiled aarch64.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
NATIVE_DIR="${ROOT_DIR}/internal/wake/native"
OUT_LIB_DIR="${NATIVE_DIR}/lib"
WORK_DIR="${WORK_DIR:-${TMPDIR:-/tmp}/ha-family-agent-tflm-build}"

TARGET_ARCH="${1:-x86_64}" # x86_64 | aarch64
MICRO_SPEECH_SHA="6dcffa1f66a76b385276f01e08061298702e59df"
TFLM_SHA="0afb6241d6e1e08e2f09efc4db2ba9eda538794c"

CC="${CC:-gcc}"
CXX="${CXX:-g++}"
AR="${AR:-ar}"
case "$TARGET_ARCH" in
  x86_64|amd64)
    TARGET_ARCH="x86_64"
    GO_ARCH="amd64"
    TFLM_PREFIX=""
    ;;
  aarch64|arm64)
    TARGET_ARCH="aarch64"
    GO_ARCH="arm64"
    if [[ "$(uname -m)" != "aarch64" ]]; then
      CC="${CC_AARCH64:-aarch64-linux-gnu-gcc}"
      CXX="${CXX_AARCH64:-aarch64-linux-gnu-g++}"
      AR="${AR_AARCH64:-aarch64-linux-gnu-ar}"
      TFLM_PREFIX="aarch64-linux-gnu-"
    else
      TFLM_PREFIX=""
    fi
    ;;
  *)
    echo "Unsupported TARGET_ARCH: ${TARGET_ARCH}" >&2
    exit 1
    ;;
esac
LIB_NAME="libwake_tflm_${GO_ARCH}.a"

mkdir -p "$WORK_DIR" "$OUT_LIB_DIR"

fetch_repo() {
  local name="$1" url="$2" dest="$3"
  if [[ ! -d "$dest" ]]; then
    echo "Fetching ${name}..."
    local tgz="${WORK_DIR}/${name}.tar.gz"
    curl -fLsS --retry 3 "$url" -o "$tgz"
    mkdir -p "$dest"
    tar -xzf "$tgz" -C "$dest" --strip-components=1
    rm -f "$tgz"
  fi
}

MSF_DIR="${WORK_DIR}/esp-micro-speech-features"
TFLM_DIR="${WORK_DIR}/tflite-micro"
fetch_repo "micro-speech" "https://github.com/esphome-libs/esp-micro-speech-features/archive/${MICRO_SPEECH_SHA}.tar.gz" "$MSF_DIR"
fetch_repo "tflite-micro" "https://github.com/tensorflow/tflite-micro/archive/${TFLM_SHA}.tar.gz" "$TFLM_DIR"

# 1. Build libtensorflow-microlite.a via TFLM's upstream Linux Makefile.
echo "Building TFLite Micro (${TARGET_ARCH})..."
make -C "$TFLM_DIR" -j"$(nproc)" -f tensorflow/lite/micro/tools/make/Makefile \
  TARGET=linux \
  TARGET_ARCH="${TARGET_ARCH}" \
  TARGET_TOOLCHAIN_PREFIX="${TFLM_PREFIX}" \
  OPTIMIZED_KERNEL_DIR="" \
  BUILD_TYPE=release \
  microlite

TFLM_GEN_DIR="${TFLM_DIR}/gen/linux_${TARGET_ARCH}_default_gcc"
TFLM_LIB="$(find "${TFLM_DIR}/gen" -name 'libtensorflow-microlite.a' | grep "${TARGET_ARCH}" | head -n 1)"
if [[ -z "$TFLM_LIB" || ! -f "$TFLM_LIB" ]]; then
  echo "ERROR: libtensorflow-microlite.a not found under ${TFLM_DIR}/gen" >&2
  exit 1
fi
echo "Built TFLM static lib: ${TFLM_LIB}"

# 2. Compile esp-micro-speech-features + wake_tflm.cpp into object files.
OBJ_DIR="${WORK_DIR}/obj_${TARGET_ARCH}"
rm -rf "$OBJ_DIR"
mkdir -p "$OBJ_DIR"

for src in "${MSF_DIR}"/src/*.c; do
  base="$(basename "$src" .c)"
  "$CC" -O2 -fPIC -I"${MSF_DIR}/include" -I"${MSF_DIR}/src" -c "$src" -o "${OBJ_DIR}/msf_${base}.o"
done

TFLM_DOWNLOADS="${TFLM_DIR}/tensorflow/lite/micro/tools/make/downloads"
"$CXX" -O2 -std=c++17 -fPIC -fno-rtti -fno-exceptions \
  -DTF_LITE_STATIC_MEMORY -DTF_LITE_STRIP_ERROR_STRINGS \
  -I"${NATIVE_DIR}" \
  -I"${MSF_DIR}/include" \
  -I"${TFLM_DIR}" \
  -I"${TFLM_DOWNLOADS}/flatbuffers/include" \
  -I"${TFLM_DOWNLOADS}/gemmlowp" \
  -I"${TFLM_DOWNLOADS}/ruy" \
  -c "${NATIVE_DIR}/wake_tflm.cpp" -o "${OBJ_DIR}/wake_tflm.o"

# 3. Merge TFLM objects + micro_speech objects + wake_tflm.o into a single libwake_tflm.a.
MERGE_DIR="${WORK_DIR}/merge_${TARGET_ARCH}"
rm -rf "$MERGE_DIR"
mkdir -p "$MERGE_DIR"
(cd "$MERGE_DIR" && "$AR" x "$TFLM_LIB")
rm -f "${OUT_LIB_DIR}/${LIB_NAME}"
"$AR" rcs "${OUT_LIB_DIR}/${LIB_NAME}" "${MERGE_DIR}"/*.o "${OBJ_DIR}"/*.o

echo "OK: built ${OUT_LIB_DIR}/${LIB_NAME} ($(du -h "${OUT_LIB_DIR}/${LIB_NAME}" | cut -f1))"
