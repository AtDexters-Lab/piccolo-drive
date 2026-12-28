#!/bin/bash
# ffmpeg.sh FILE [here]: builds the program that makes the small copies of films, from the
# sources of FFmpeg and x264, for Windows or for this computer. ffmpeg.sh sources only
# fetches them. The program can do what the app asks of it and nothing else: read the
# films of cameras and editing programs, and write H.264. It has no network, and nothing
# that reads or makes AAC sound: that is copied as it is.
#
# Needs Ubuntu's packages gcc-mingw-w64-x86-64-posix and nasm. The sources are kept in
# SOURCES (~/.cache/piccolo-drive); what is missing is fetched, and all of it is checked.
set -e
out=$(realpath "${1:?which file?}"); sources=${SOURCES:-$HOME/.cache/piccolo-drive}; host=x86_64-w64-mingw32
case $2 in
  here) tool=; x264for=(); for=(--enable-pthreads); made=ffmpeg;;
  *) tool=$host-; x264for=(--host=$host --cross-prefix=$tool); made=ffmpeg.exe
     for=(--arch=x86_64 --target-os=mingw32 --cross-prefix=$tool --enable-w32threads --extra-ldflags='-static -Wl,--no-insert-timestamp');;
esac
x264=b35605ace3ddf7c1a5d67a2eb553f034aef41d55 ffmpeg=8.1.4
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
export SOURCE_DATE_EPOCH=1764524784 LC_ALL=C

# unpack NAME SHA-256-OF-THE-TAR URL: the packing around a tar can change, the tar cannot
unpack() {
  local tar="$work/${1%.*}" sum
  mkdir -p "$sources"
  [ -f "$sources/$1" ] || { curl -fsSL -o "$work/$1" "$3"; mv "$work/$1" "$sources/$1"; }
  case $1 in *.xz) xz -dc "$sources/$1";; *) bzip2 -dc "$sources/$1";; esac > "$tar"
  sum=$(sha256sum < "$tar" | cut -c1-64)
  [ "$sum" = "$2" ] || { echo "$1 is not what it should be: $sum"; exit 1; }
  tar -C "$work" -xf "$tar"; rm "$tar"
}
unpack "x264-$x264.tar.bz2" df62afece4eecef8ddf196f115dfec6e936a21b04ec2117a0f4e412de29b20e5 "https://code.videolan.org/videolan/x264/-/archive/$x264/x264-$x264.tar.bz2"
unpack "ffmpeg-$ffmpeg.tar.xz" 2940d565808a27c97a7639e1be5b6ac638977c52ce27d57ade3732bd63eef776 "https://ffmpeg.org/releases/ffmpeg-$ffmpeg.tar.xz"

[ "$1" != sources ] || exit 0

cd "$work/x264-$x264"
./configure "${x264for[@]}" --prefix="$work/x264" --enable-static --disable-cli \
  --disable-opencl --bit-depth=8 --chroma-format=420 > "$work/log" 2>&1 || { tail -20 "$work/log"; exit 1; }
make -j"${JOBS:-$(nproc)}" install-lib-static >> "$work/log" 2>&1 || { tail -20 "$work/log"; exit 1; }

list() { local k=$1; shift; printf -- "--enable-$k=%s " "$@"; }
cd "$work/ffmpeg-$ffmpeg"
PKG_CONFIG_LIBDIR="$work/x264/lib/pkgconfig" ./configure "${for[@]}" \
  --pkg-config=pkg-config --pkg-config-flags=--static \
  --disable-everything --disable-autodetect --disable-network --disable-doc --disable-debug --disable-avdevice \
  --disable-programs --enable-ffmpeg --enable-gpl --enable-libx264 \
  $(list protocol fd file pipe) \
  $(list demuxer mov mxf matroska avi mpegts) \
  $(list parser h264 hevc mpegvideo dnxhd mjpeg aac ac3 mpegaudio flac opus vorbis) \
  $(list decoder h264 hevc prores dnxhd cfhd mpeg2video mjpeg pcm_{s16,s24,s32,f32}{le,be} pcm_bluray ac3 mp2 mp3 flac alac opus vorbis) \
  $(list filter scale format transpose hflip vflip rotate null copy aformat aresample anull) \
  $(list bsf aac_adtstoasc) \
  $(list encoder libx264 pcm_s16le wrapped_avframe) \
  $(list muxer mov null) > "$work/log" 2>&1 || { tail -20 "$work/log" ffbuild/config.log; exit 1; }
make -j"${JOBS:-$(nproc)}" $made >> "$work/log" 2>&1 || { tail -30 "$work/log"; exit 1; }
${tool}strip -s -o "$out" $made
