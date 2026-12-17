#!/usr/bin/env bash
# Packages a Linux payload from app/build-linux.sh (plus metadata.mjs output) as a
# Debian package. Run on the payload's own architecture: dpkg-shlibdeps reads the
# desktop app's shared library needs to write Depends. Needs dpkg-dev.
# The package is reproducible for a given payload and SOURCE_DATE_EPOCH.
#
#   installer/build-deb.sh <payload-dir> <version> <out.deb>
set -euo pipefail

payload="$(cd "${1:?usage: build-deb.sh <payload-dir> <version> <out.deb>}" && pwd)"
version="${2:?version}"
out="${3:?out.deb}"
here="$(cd "$(dirname "$0")" && pwd)"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "invalid version: $version" >&2; exit 1; }
for f in ztg-tftp ztg-tftp-desktop THIRD-PARTY-NOTICES.txt tftp.cdx.json; do
  [ -f "$payload/$f" ] || { echo "payload is missing $f" >&2; exit 1; }
done

case "$(file -b "$payload/ztg-tftp-desktop")" in
  *x86-64*) arch=amd64 ;;
  *aarch64*) arch=arm64 ;;
  *) echo 'unsupported desktop binary architecture' >&2; exit 1 ;;
esac
[ "$(dpkg --print-architecture)" = "$arch" ] || { echo "build the $arch package on $arch" >&2; exit 1; }

export SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git -C "$here" log -1 --format=%ct 2>/dev/null || date +%s)}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
root="$work/root"
doc="$root/usr/share/doc/ztg-tftp"

install -D -m 0755 "$payload/ztg-tftp" "$root/usr/bin/ztg-tftp"
install -D -m 0755 "$payload/ztg-tftp-desktop" "$root/usr/bin/ztg-tftp-desktop"
install -D -m 0644 "$here/linux/sh.ztg.tftp.desktop" "$root/usr/share/applications/sh.ztg.tftp.desktop"
install -D -m 0644 "$here/../app/winres/icon.png" "$root/usr/share/icons/hicolor/512x512/apps/ztg-tftp.png"
install -D -m 0644 "$here/linux/README.Debian" "$doc/README.Debian"
install -D -m 0644 "$payload/THIRD-PARTY-NOTICES.txt" "$doc/THIRD-PARTY-NOTICES.txt"
install -D -m 0644 "$payload/tftp.cdx.json" "$doc/tftp.cdx.json"
# The CLI is pure Go and static on purpose: it runs unchanged on any glibc or musl
# distribution and in minimal containers. Only the desktop app links system libraries.
mkdir -p "$root/usr/share/lintian/overrides"
echo 'ztg-tftp: statically-linked-binary [usr/bin/ztg-tftp]' >"$root/usr/share/lintian/overrides/ztg-tftp"
cat >"$doc/copyright" <<'EOF'
Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/
Upstream-Name: ZTG TFTP
Source: https://github.com/zerotrustgarage/tools/tree/main/tftp

Files: *
Copyright: 2026 Zero Trust Garage
License: other
 Distributed by Zero Trust Garage. License texts for the third-party modules
 linked into these programs are in
 /usr/share/doc/ztg-tftp/THIRD-PARTY-NOTICES.txt, and the components are
 listed in /usr/share/doc/ztg-tftp/tftp.cdx.json (CycloneDX SBOM).
EOF
date -u -d "@$SOURCE_DATE_EPOCH" "+ztg-tftp ($version) stable; urgency=medium%n%n  * Release $version. Notes:%n    https://github.com/zerotrustgarage/tools/releases/tag/tftp-v$version%n%n -- Zero Trust Garage <noreply@ztg.sh>  %a, %d %b %Y %H:%M:%S +0000" |
  gzip -9n >"$doc/changelog.gz"

# Depends from the desktop app's real shared library needs, plus setcap for postinst.
mkdir -p "$work/debian"
printf 'Source: ztg-tftp\n\nPackage: ztg-tftp\nArchitecture: any\n' >"$work/debian/control"
shlibs="$(cd "$work" && dpkg-shlibdeps -O "$root/usr/bin/ztg-tftp-desktop" 2>/dev/null | sed -n 's/^shlibs:Depends=//p')"
[ -n "$shlibs" ] || { echo 'dpkg-shlibdeps found no dependencies' >&2; exit 1; }
rm -rf "$work/debian"

mkdir -p "$root/DEBIAN"
install -m 0755 "$here/linux/postinst" "$root/DEBIAN/postinst"
size="$(du -sk --exclude=DEBIAN "$root" | cut -f1)"
cat >"$root/DEBIAN/control" <<EOF
Package: ztg-tftp
Version: $version
Architecture: $arch
Maintainer: Zero Trust Garage <noreply@ztg.sh>
Installed-Size: $size
Depends: $shlibs, libcap2-bin
Section: net
Priority: optional
Homepage: https://github.com/zerotrustgarage/tools/tree/main/tftp
Description: time-boxed TFTP server and client for technicians
 ZTG TFTP serves firmware and configuration files to network devices for one
 job at a time, read-only by default, with an optional private drop box for
 collected files and an audit record for every request. An FTP server mode is
 available for devices that cannot use TFTP.
 .
 TFTP has no authentication or encryption, and FTP mode is cleartext,
 password included. Never use either for CUI.
EOF
(cd "$root" && find usr -type f -print0 | LC_ALL=C sort -z | xargs -0 md5sum >DEBIAN/md5sums)
chmod 0644 "$root/DEBIAN/control" "$root/DEBIAN/md5sums"
find "$root" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +

mkdir -p "$(dirname "$out")"
dpkg-deb --root-owner-group -Zxz --build "$root" "$out" >/dev/null
dpkg-deb --info "$out" | sed -n '/Package:/,$p'
