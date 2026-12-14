#!/bin/sh
# Builds release archives and checksums into dist/.
#
# Usage: scripts/build-release.sh <version>    (for example 1.2.3, without a leading v)
#
# Writes dist/receipt-relay_<version>_linux_{arm64,amd64}.tar.gz and
# dist/checksums.txt. Each archive holds receipt-relay, receipt-relay.service,
# README.md, and LICENSE at the top level. Requires go, tar, gzip, and sha256sum.

set -eu

[ "$#" -eq 1 ] || {
    echo "usage: $0 <version>" >&2
    exit 1
}
VERSION=${1#v}
case $VERSION in
    '' | *[!0-9A-Za-z.+-]*)
        echo "invalid version: $1" >&2
        exit 1
        ;;
esac

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
rm -rf dist
mkdir dist

for arch in arm64 amd64; do
    name="receipt-relay_${VERSION}_linux_${arch}"
    stage="dist/stage-$arch"
    mkdir "$stage"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X main.version=$VERSION" \
        -o "$stage/receipt-relay" ./cmd/receipt-relay
    cp packaging/receipt-relay.service README.md LICENSE "$stage/"
    tar -C "$stage" -cf - receipt-relay receipt-relay.service README.md LICENSE |
        gzip -n >"dist/$name.tar.gz"
    rm -rf "$stage"
done

(cd dist && sha256sum -- *.tar.gz >checksums.txt)
echo "Built release $VERSION in dist/"
