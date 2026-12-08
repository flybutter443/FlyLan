#!/usr/bin/env bash
# Builds the small Windows ffmpeg.exe the agent ships with: desktop capture
# (ddagrab, gdigrab), scaling and H.264 encoding (x264, NVENC, AMF, Media
# Foundation) to FLV on a pipe — nothing else. The full FFmpeg-Builds binary
# is 168 MB; this one fits in a plugin package. Output:
# third_party/ffmpeg/ffmpeg.exe (GPL, x264).
#
#   WORK=/tmp/ffbuild scripts/build-ffmpeg.sh
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
WORK=${WORK:-/tmp/ffbuild}
FFMPEG_TAG=${FFMPEG_TAG:-n8.1}
X264_REF=${X264_REF:-stable}
NVHDR_TAG=${NVHDR_TAG:-n12.1.14.0}
AMF_REF=${AMF_REF:-v1.4.36}
host=x86_64-w64-mingw32
prefix=$WORK/prefix
mkdir -p "$WORK" "$prefix"
cd "$WORK"

fetch() { # fetch <dir> <url of tar.gz>
	[ -d "$1" ] && return
	mkdir -p "$1.tmp"
	curl -fsSL "$2" | tar -xz -C "$1.tmp" --strip-components=1
	mv "$1.tmp" "$1"
}
fetch ffmpeg "https://codeload.github.com/FFmpeg/FFmpeg/tar.gz/refs/tags/$FFMPEG_TAG"
fetch x264 "https://code.videolan.org/videolan/x264/-/archive/$X264_REF/x264-$X264_REF.tar.gz"
fetch nv-codec-headers "https://codeload.github.com/FFmpeg/nv-codec-headers/tar.gz/refs/tags/$NVHDR_TAG"
if [ ! -d amf ]; then # only the public headers of the (large) AMF repo
	git clone -q --depth 1 --branch "$AMF_REF" --filter=blob:none --sparse https://github.com/GPUOpen-LibrariesAndSDKs/AMF.git amf
	git -C amf sparse-checkout set amf/public/include
fi
mkdir -p "$prefix/include/AMF"
cp -r amf/amf/public/include/* "$prefix/include/AMF/"

make -C nv-codec-headers PREFIX="$prefix" install >/dev/null

if [ ! -f "$prefix/lib/libx264.a" ]; then
	(cd x264 && ./configure --host=$host --cross-prefix=$host- --prefix="$prefix" \
		--enable-static --disable-cli --bit-depth=8 --chroma-format=420 \
		--disable-opencl --disable-avs --disable-swscale --disable-lavf --disable-ffms --disable-gpac --disable-lsmash \
		&& make -j"$(nproc)" && make install) >/dev/null
fi

cd ffmpeg
if [ -f "$repo/scripts/patches/ffmpeg-scale-d3d11.patch" ]; then
	if patch -p1 --dry-run -N --silent < "$repo/scripts/patches/ffmpeg-scale-d3d11.patch" >/dev/null 2>&1; then
		patch -p1 -N < "$repo/scripts/patches/ffmpeg-scale-d3d11.patch"
	elif ! patch -p1 --dry-run -R --silent < "$repo/scripts/patches/ffmpeg-scale-d3d11.patch" >/dev/null 2>&1; then
		echo "failed to apply ffmpeg-scale-d3d11.patch" >&2
		exit 1
	fi
fi
PKG_CONFIG_PATH="$prefix/lib/pkgconfig" ./configure \
	--target-os=mingw32 --arch=x86_64 --cross-prefix=$host- --pkg-config=pkg-config --pkg-config-flags=--static \
	--extra-cflags="-I$prefix/include" --extra-ldflags="-L$prefix/lib -static" \
	--enable-gpl --enable-static --disable-shared --disable-autodetect --disable-everything \
	--disable-doc --disable-htmlpages --disable-manpages --disable-podpages --disable-txtpages \
	--disable-network --disable-ffprobe --disable-ffplay --disable-debug \
	--enable-w32threads --enable-d3d11va --enable-ffnvcodec --enable-nvenc --enable-amf --enable-mediafoundation --enable-libx264 \
	--enable-avdevice --enable-avfilter --enable-swscale \
	--enable-indev=lavfi,gdigrab \
	--enable-filter=ddagrab,scale_d3d11,hwdownload,hwupload,hwmap,format,scale,null,color,testsrc2,fps,setpts \
	--enable-encoder=libx264,h264_nvenc,h264_amf,h264_mf \
	--enable-decoder=wrapped_avframe,bmp,rawvideo \
	--enable-muxer=flv,null \
	--enable-protocol=pipe,file \
	--enable-bsf=h264_mp4toannexb,extract_extradata >/dev/null
make -j"$(nproc)" >/dev/null
$host-strip ffmpeg.exe
mkdir -p "$repo/third_party/ffmpeg"
cp ffmpeg.exe "$repo/third_party/ffmpeg/ffmpeg.exe"
{
	echo "ffmpeg.exe built by scripts/build-ffmpeg.sh"
	echo "FFmpeg $FFMPEG_TAG (GPL v2+ because of libx264), x264 $X264_REF, nv-codec-headers $NVHDR_TAG, AMF headers $AMF_REF, Media Foundation (h264_mf)"
	echo "Sources: https://github.com/FFmpeg/FFmpeg https://code.videolan.org/videolan/x264"
} > "$repo/third_party/ffmpeg/README.txt"
ls -la "$repo/third_party/ffmpeg/ffmpeg.exe"
