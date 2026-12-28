#!/bin/bash
# build.sh [FOLDER]: builds everything into one folder ("out" beside this file): the
# Windows programs, and the box's part for this PC and for the TV box. Also checks
# that the core, which all our programs share, still builds for the systems it is
# meant for. Fails if one of them fails.
cd "$(dirname "$0")" || exit 1
out=${1:-out}
python3 -I tools/make-resources.py && python3 -I tools/make-licences.py || exit 1
mkdir -p "$out/linux" "$out/box"
export CGO_ENABLED=0
parts=()
part() { "$@" & parts+=($!); }
go="go build -buildvcs=false -trimpath"
GOOS=windows part $go -ldflags "-s -w" -o "$out/" ./cmd/piccolo-drive ./cmd/driveprobe
GOOS=windows part $go -ldflags "-s -w -H=windowsgui" -o "$out/Piccolo Drive.exe" ./cmd/piccolo
part $go -o "$out/linux/" ./cmd/piccolo-share ./cmd/slowline
GOARCH=arm GOARM=7 part $go -ldflags "-s -w" -o "$out/box/" ./cmd/piccolo-share
for s in windows/amd64 windows/arm64 darwin/arm64 darwin/amd64 android/arm64 ios/arm64; do
  core="direct link ranges share small wire"
  [[ $s = windows/* ]] || core+=" remote" # Namek's library does not build for Windows yet
  GOOS=${s%/*} GOARCH=${s#*/} part go build -buildvcs=false $(printf './core/%s ' $core)
done
bad=0
for p in "${parts[@]}"; do wait "$p" || bad=1; done
# For people to download: browsers hide a program that comes alone and is not signed.
python3 -I -c 'import sys, zipfile
with zipfile.ZipFile(sys.argv[1] + "/PiccoloDrive.zip", "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    z.write(sys.argv[1] + "/Piccolo Drive.exe", "Piccolo Drive.exe")' "$out" || bad=1
exit $bad
