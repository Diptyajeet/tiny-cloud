#!/bin/sh
# Builds release archives into dist/. Usage: release.sh <version> [os/arch...]
# macOS and Windows get the same program; there it only works as a client.
set -eu
cd "$(dirname "$0")/.."
version=$1; shift
[ $# -gt 0 ] || set -- linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
mkdir -p dist
for t in "$@"; do
	os=${t%/*} arch=${t#*/} ext=''
	[ "$os" != windows ] || ext=.exe
	name=tcloud_${version}_${os}_${arch}
	dir=$(mktemp -d)
	mkdir "$dir/$name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$dir/$name/tcloud$ext" ./cmd/tcloud
	cp LICENSE README.md "$dir/$name/"
	if [ "$os" = linux ]; then cp scripts/install.sh scripts/uninstall.sh "$dir/$name/"; fi
	if [ "$os" = windows ]; then
		(cd "$dir" && zip -qr - "$name") >"dist/$name.zip"
	else
		tar -C "$dir" --owner=0 --group=0 -czf "dist/$name.tar.gz" "$name"
	fi
	rm -rf "$dir"
done
cd dist && sha256sum tcloud_"$version"_* >checksums.txt && cat checksums.txt
