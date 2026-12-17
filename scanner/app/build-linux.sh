#!/usr/bin/env bash
# Builds the ZTG Scanner desktop app and CLI for Linux on the machine's own
# architecture (amd64 or arm64). The desktop app links GTK 3 and WebKitGTK 4.1
# through cgo, so it cannot be cross-compiled here: arm64 builds run on an arm64
# runner. The CLI is pure Go. Needs libgtk-3-dev and libwebkit2gtk-4.1-dev.
#
#   app/build-linux.sh 0.8.0 [out-dir]
set -euo pipefail

version="${1:?usage: build-linux.sh <version> [out-dir]}"
[[ "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]] || { echo "invalid version" >&2; exit 2; }
here="$(cd "$(dirname "$0")" && pwd)"
out="$(mkdir -p "${2:-$here/dist-linux}" && cd "${2:-$here/dist-linux}" && pwd)"

arch="$(go env GOARCH)"
case "$arch" in amd64 | arm64) ;; *) echo "unsupported architecture: $arch" >&2; exit 1 ;; esac
[ "$(go env GOOS)" = linux ] || { echo 'build-linux.sh runs on Linux' >&2; exit 1; }

commit="$(git -C "$here" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
ldflags="-s -w -buildid= -X main.version=${version}+${commit}"

cd "$here"
# webkit2_41 selects WebKitGTK 4.1 (libsoup 3), the only WebKitGTK API in Ubuntu 24.04.
GOOS=linux GOARCH="$arch" CGO_ENABLED=1 go build -mod=readonly -buildvcs=false -trimpath -buildmode=pie \
  -tags desktop,production,webkit2_41 -ldflags "$ldflags" -o "$out/ztg-scanner-desktop" .

(cd .. && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -mod=readonly -buildvcs=false -trimpath \
  -ldflags "$ldflags" -o "$out/ztg-scanner" ./cmd/ztg-scanner)

(cd "$out" && sha256sum ztg-scanner-desktop ztg-scanner >SHA256SUMS.txt && cat SHA256SUMS.txt)
