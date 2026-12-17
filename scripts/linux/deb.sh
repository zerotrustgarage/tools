# Shared Debian packaging for ZTG tools. Source it from a tool's build-deb.sh:
#
#   . scripts/linux/deb.sh
#   deb_begin ztg-tool 1.2.3 "ZTG Tool" path/to/desktop-binary
#   deb_file 0755 payload/ztg-tool /usr/bin/ztg-tool
#   deb_doc payload/THIRD-PARTY-NOTICES.txt
#   deb_finish out.deb utils https://... "summary line" description.txt [extra Depends]
#
# The package is reproducible for a given payload and SOURCE_DATE_EPOCH. Depends comes from
# dpkg-shlibdeps on the binary named in deb_begin, so build each architecture on that
# architecture. Needs dpkg-dev. Linux packages are not code-signed: releases cover them with
# SHA256SUMS.txt and a provenance attestation (docs/updates.md).

DEB_MAINTAINER='Zero Trust Garage <noreply@ztg.sh>'

deb_die() { echo "deb: $*" >&2; exit 1; }

# deb_begin <package> <version> <upstream name> <binary for arch and shlibs>
deb_begin() {
  deb_package="$1" deb_version="$2" deb_upstream="$3" deb_elf="$4"
  echo "$deb_version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || deb_die "invalid version: $deb_version"
  [ -f "$deb_elf" ] || deb_die "missing $deb_elf"
  case "$(file -b "$deb_elf")" in
    *x86-64*) deb_arch=amd64 ;;
    *aarch64*) deb_arch=arm64 ;;
    *) deb_die "unsupported binary architecture: $deb_elf" ;;
  esac
  [ "$(dpkg --print-architecture)" = "$deb_arch" ] || deb_die "build the $deb_arch package on $deb_arch"
  : "${SOURCE_DATE_EPOCH:=$(git log -1 --format=%ct 2>/dev/null || date +%s)}"
  export SOURCE_DATE_EPOCH
  deb_work="$(mktemp -d)"
  deb_root="$deb_work/root"
  deb_docdir="$deb_root/usr/share/doc/$deb_package"
  mkdir -p "$deb_docdir" "$deb_root/DEBIAN"
}

# deb_file <mode> <source> <absolute destination>
deb_file() {
  [ -f "$2" ] || deb_die "missing $2"
  install -D -m "$1" "$2" "$deb_root$3"
}

# deb_doc <source> [name]: a 0644 file in /usr/share/doc/<package>/
deb_doc() { deb_file 0644 "$1" "/usr/share/doc/$deb_package/${2:-$(basename "$1")}"; }

# deb_postinst <script>
deb_postinst() { [ -f "$1" ] || deb_die "missing $1"; install -m 0755 "$1" "$deb_root/DEBIAN/postinst"; }

# deb_lintian_override <tag and path>, for example: statically-linked-binary [usr/bin/ztg-tool]
deb_lintian_override() {
  mkdir -p "$deb_root/usr/share/lintian/overrides"
  echo "$deb_package: $1" >>"$deb_root/usr/share/lintian/overrides/$deb_package"
}

# deb_finish <out.deb> <section> <homepage> <summary> <description file> [extra Depends]
deb_finish() {
  out="$1" section="$2" homepage="$3" summary="$4" description="$5" extra="${6:-}"
  [ -f "$description" ] || deb_die "missing $description"
  cat >"$deb_docdir/copyright" <<EOF
Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/
Upstream-Name: $deb_upstream
Source: $homepage

Files: *
Copyright: 2026 Zero Trust Garage
License: other
 Distributed by Zero Trust Garage. License texts for the third-party
 components in these programs are in
 /usr/share/doc/$deb_package/THIRD-PARTY-NOTICES.txt.
EOF
  date -u -d "@$SOURCE_DATE_EPOCH" "+$deb_package ($deb_version) stable; urgency=medium%n%n  * Release $deb_version. Notes:%n    https://github.com/zerotrustgarage/tools/releases%n%n -- $DEB_MAINTAINER  %a, %d %b %Y %H:%M:%S +0000" |
    gzip -9n >"$deb_docdir/changelog.gz"

  mkdir -p "$deb_work/debian"
  printf 'Source: %s\n\nPackage: %s\nArchitecture: any\n' "$deb_package" "$deb_package" >"$deb_work/debian/control"
  shlibs="$(cd "$deb_work" && dpkg-shlibdeps -O "$deb_elf" 2>/dev/null | sed -n 's/^shlibs:Depends=//p')"
  [ -n "$shlibs" ] || deb_die 'dpkg-shlibdeps found no dependencies'
  rm -rf "$deb_work/debian"
  depends="$shlibs${extra:+, $extra}"

  size="$(du -sk --exclude=DEBIAN "$deb_root" | cut -f1)"
  {
    printf 'Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: %s\n' "$deb_package" "$deb_version" "$deb_arch" "$DEB_MAINTAINER"
    printf 'Installed-Size: %s\nDepends: %s\nSection: %s\nPriority: optional\nHomepage: %s\n' "$size" "$depends" "$section" "$homepage"
    printf 'Description: %s\n' "$summary"
    sed -e 's/^$/./' -e 's/^/ /' "$description"
  } >"$deb_root/DEBIAN/control"
  (cd "$deb_root" && find usr -type f -print0 | LC_ALL=C sort -z | xargs -0 md5sum >DEBIAN/md5sums)
  chmod 0644 "$deb_root/DEBIAN/control" "$deb_root/DEBIAN/md5sums"
  find "$deb_root" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
  mkdir -p "$(dirname "$out")"
  dpkg-deb --root-owner-group -Zxz --build "$deb_root" "$out" >/dev/null
  rm -rf "$deb_work"
  dpkg-deb --info "$out" | sed -n '/Package:/,$p'
}
