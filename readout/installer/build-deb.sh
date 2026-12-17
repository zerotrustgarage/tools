#!/usr/bin/env bash
# Packages the Linux Readout binary (built with `npx tauri build --no-bundle` on the same
# architecture) and its notices as a Debian package, with scripts/linux/deb.sh.
#
#   installer/build-deb.sh <ztg-readout binary> <THIRD-PARTY-NOTICES.txt> <version> <out.deb>
set -euo pipefail

exe="$(realpath "${1:?usage: build-deb.sh <binary> <notices> <version> <out.deb>}")"
notices="$(realpath "${2:?notices}")"
version="${3:?version}"
out="$(realpath -m "${4:?out.deb}")"
here="$(cd "$(dirname "$0")" && pwd)"
cd "$here"
. ../../scripts/linux/deb.sh

deb_begin ztg-readout "$version" "ZTG Readout" "$exe"
deb_file 0755 "$exe" /usr/bin/ztg-readout
deb_file 0644 linux/sh.ztg.readout.desktop /usr/share/applications/sh.ztg.readout.desktop
deb_file 0644 ../src-tauri/icons/icon.png /usr/share/icons/hicolor/512x512/apps/ztg-readout.png
deb_file 0644 ../src-tauri/icons/128x128.png /usr/share/icons/hicolor/128x128/apps/ztg-readout.png
deb_doc linux/README.Debian
deb_doc "$notices" THIRD-PARTY-NOTICES.txt
deb_finish "$out" editors https://github.com/zerotrustgarage/tools/tree/main/readout \
  "source-faithful Markdown editor and viewer" linux/description.txt
