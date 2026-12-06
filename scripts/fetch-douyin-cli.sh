#!/bin/sh
set -eu

# Digests from the official SHA256SUMS-1.0.12 release manifest.
version=1.0.12
platform=${1:?target OS}-${2:?target architecture}
dest=${3:?destination directory}
case "$platform" in
  darwin-amd64)  digest=9c9d56f3c1d2b1f4f435a076843754f432bfeef33695582338678156ea8f11a0 ;;
  darwin-arm64)  digest=fdf9dba0a5b3831c256dc6ac3dc3bf87d56c0c89b132ba08a1944ccd84f4138a ;;
  linux-amd64)   digest=a8b0ab5a509578f9fcf4fa7539afb4931a71bdec45dd77859fd4316bb6ca7cf1 ;;
  linux-arm64)   digest=b29a543193581d004aff43f239304b319cb955bda3e6ba58082033211883faf8 ;;
  windows-amd64) digest=4b591df97558135e681aa449396fe9a629fae6fb9c3b1d02972c873ac85ce77b ;;
  windows-arm64) digest=6fe392cb02bf2249c0b803df9fff40362c45b9cdfc01788a1ad624b8c88c9643 ;;
  *) echo "Unsupported Douyin CLI target: $platform" >&2; exit 1 ;;
esac

binary=douyin-open-cli
ext=tar.gz
if [ "$1" = windows ]; then
  binary=douyin-open-cli.exe
  ext=zip
fi
mkdir -p "$dest"
tmp=$(mktemp -d "$dest/.douyin-cli.XXXXXX")
trap 'rm -f "$tmp/archive" "$tmp/$binary"; rmdir "$tmp"' EXIT
base=https://lf-aihub.douyinpic.com/obj/developer/douyin-open-cli
curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 15 --max-time 180 \
  "$base/douyin-open-cli-$version-$platform.$ext" -o "$tmp/archive"
printf '%s  %s\n' "$digest" "$tmp/archive" | sha256sum -c -
if [ "$ext" = zip ]; then
  unzip -p "$tmp/archive" "$binary" > "$tmp/$binary"
else
  tar -xzOf "$tmp/archive" "$binary" > "$tmp/$binary"
fi
chmod 755 "$tmp/$binary"
mv -f "$tmp/$binary" "$dest/$binary"
