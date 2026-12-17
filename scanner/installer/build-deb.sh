#!/usr/bin/env bash
# Packages a Linux payload from app/build-linux.sh (plus metadata.mjs output) as a
# Debian package, with the shared helpers in scripts/linux/deb.sh. Run on the payload's
# own architecture. Reproducible for a given payload and SOURCE_DATE_EPOCH.
#
#   installer/build-deb.sh <payload-dir> <version> <out.deb>
set -euo pipefail

payload="$(cd "${1:?usage: build-deb.sh <payload-dir> <version> <out.deb>}" && pwd)"
version="${2:?version}"
out="$(realpath -m "${3:?out.deb}")"
here="$(cd "$(dirname "$0")" && pwd)"
cd "$here"
. ../../scripts/linux/deb.sh

deb_begin ztg-scanner "$version" "ZTG Scanner" "$payload/ztg-scanner-desktop"
deb_file 0755 "$payload/ztg-scanner" /usr/bin/ztg-scanner
deb_file 0755 "$payload/ztg-scanner-desktop" /usr/bin/ztg-scanner-desktop
deb_file 0644 linux/sh.ztg.scanner.desktop /usr/share/applications/sh.ztg.scanner.desktop
deb_file 0644 ../app/winres/icon.png /usr/share/icons/hicolor/512x512/apps/ztg-scanner.png
deb_doc linux/README.Debian
deb_doc "$payload/THIRD-PARTY-NOTICES.txt"
deb_doc "$payload/scanner.cdx.json"
# The CLI is pure Go and static on purpose: it runs unchanged on any glibc or musl
# distribution and in minimal containers. Only the desktop app links system libraries.
deb_lintian_override 'statically-linked-binary [usr/bin/ztg-scanner]'
deb_finish "$out" net https://github.com/zerotrustgarage/tools/tree/main/scanner \
  "network discovery and inventory for technicians" linux/description.txt
