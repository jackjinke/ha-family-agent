#!/bin/sh
set -eu

source_arch=$1
target_arch=$2
case "$target_arch" in
  amd64)
    triplet=x86_64-linux-gnu
    loader=ld-linux-x86-64.so.2
    asset=sherpa-onnx-v1.12.27-linux-x64-shared-no-tts.tar.bz2
    digest=94da459ce1eaa67468d2b421147a6d3577a10bad5c457715276761ba90ecad43
    cross_libc=libc6-dev-amd64-cross
    ;;
  arm64)
    triplet=aarch64-linux-gnu
    loader=ld-linux-aarch64.so.1
    asset=sherpa-onnx-v1.12.27-linux-aarch64-shared-cpu.tar.bz2
    digest=626136058eada103d257640dd46efaa654f2c8f83d416f66cee57eb99af698ac
    cross_libc=libc6-dev-arm64-cross
    ;;
  *) echo "Unsupported speaker helper architecture: $target_arch" >&2; exit 1 ;;
esac

cc=gcc
set -- bzip2=1.0.8-5+b1
if [ "$source_arch" != "$target_arch" ]; then
  set -- "$@" "gcc-$triplet=4:12.2.0-3" "$cross_libc=2.36-8cross1"
  cc=$triplet-gcc
fi
apt-get update
apt-get install -y --no-install-recommends "$@"

fetch() {
  curl -fLsS --retry 2 "$1" -o "$2"
  printf '%s  %s\n' "$3" "$2" | sha256sum -c -
}

mkdir -p /bundle/lib /bundle/licenses /build/include/sherpa-onnx/c-api /build/sherpa
fetch "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.12.27/$asset" /build/sherpa.tar.bz2 "$digest"
# The ARM archive does not contain headers. Use the same separately pinned header on both architectures.
sherpa_src=https://raw.githubusercontent.com/k2-fsa/sherpa-onnx/v1.12.27
fetch "$sherpa_src/sherpa-onnx/c-api/c-api.h" /build/include/sherpa-onnx/c-api/c-api.h f6b88279516f606e20b6805f9305306c7ee5622a8af6fedd94cc3809aaf245bb
fetch "$sherpa_src/LICENSE" /bundle/licenses/sherpa-onnx.txt cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30
ort_src=https://raw.githubusercontent.com/microsoft/onnxruntime/v1.23.2
fetch "$ort_src/LICENSE" /bundle/licenses/onnxruntime.txt 2f07c72751aed99790b8a4869cf2311df85a860b22ded05fa22803587a48922c
fetch "$ort_src/ThirdPartyNotices.txt" /bundle/licenses/onnxruntime-third-party.txt e9e90971a8e75a9a8ac0c6412e29c1202d079998389915aa485f46c816c3b4cc

tar -xjf /build/sherpa.tar.bz2 -C /build/sherpa --strip-components=1
for lib in libsherpa-onnx-c-api.so libonnxruntime.so; do
  cp -L "/build/sherpa/lib/$lib" /bundle/lib/
done
for lib in "$loader" libc.so.6 libm.so.6 libdl.so.2 libpthread.so.0 librt.so.1 libstdc++.so.6 libgcc_s.so.1; do
  cp -L "/runtime/lib/$triplet/$lib" /bundle/lib/
done
ln -s "lib/$loader" /bundle/ld.so
cp /runtime/licenses/libc6/copyright /bundle/licenses/glibc.txt
cp /runtime/licenses/gcc-12-base/copyright /bundle/licenses/gcc-runtime.txt
for license in GPL-2 GPL-3 LGPL-2.1; do
  cp "/runtime/common-licenses/$license" /bundle/licenses/
done
install -m 755 embed /bundle/embed

CGO_ENABLED=1 GOOS=linux GOARCH="$target_arch" CC="$cc" \
  CGO_CFLAGS=-I/build/include CGO_LDFLAGS='-L/bundle/lib -Wl,-rpath-link,/bundle/lib' \
  go build -tags speaker_helper -trimpath -ldflags='-s -w' -o /bundle/speaker-embed main.go
