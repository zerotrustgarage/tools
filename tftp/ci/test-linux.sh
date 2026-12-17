#!/usr/bin/env bash
# Installs a ZTG TFTP .deb on a disposable Ubuntu machine and tests what a technician
# gets: files, launcher, the port capability, serving TFTP and FTP on ports 69 and 21
# as an ordinary user, the desktop window, and a clean purge. Run as root, on the
# package's architecture, with Xvfb, curl, desktop-file-utils and x11-utils installed.
#
#   sudo tftp/ci/test-linux.sh <ztg-tftp_X.Y.Z_arch.deb> <X.Y.Z> [screenshot-dir]
set -euo pipefail

deb="$(realpath "${1:?usage: test-linux.sh <deb> <version> [screenshot-dir]}")"
version="${2:?version}"
shots="${3:-}"
user=ztg-ci
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
as_user() { runuser -u "$user" -- env HOME="/home/$user" "$@"; }

[ "$(id -u)" = 0 ] || fail 'run as root'
dpkg -s ztg-tftp >/dev/null 2>&1 && fail 'ztg-tftp is already installed on this test machine'
id "$user" >/dev/null 2>&1 || useradd -m "$user"
work="$(mktemp -d)"
chmod 755 "$work"
cleanup() {
  pkill -u "$user" -f ztg-tftp || true
  [ -n "${xvfb:-}" ] && kill "$xvfb" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

lintian --tag-display-limit 0 --fail-on error "$deb"
ok 'lintian reports no errors'
[ "$(dpkg-deb -f "$deb" Version)" = "$version" ] || fail 'package version does not match'

DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$deb" >/dev/null
for f in /usr/bin/ztg-tftp /usr/bin/ztg-tftp-desktop /usr/share/applications/sh.ztg.tftp.desktop \
  /usr/share/icons/hicolor/512x512/apps/ztg-tftp.png /usr/share/doc/ztg-tftp/copyright; do
  [ -f "$f" ] || fail "missing $f"
done
# Minimized Ubuntu images drop /usr/share/doc at install (except copyright), so check the package.
contents="$(dpkg-deb -c "$deb")"
for f in THIRD-PARTY-NOTICES.txt tftp.cdx.json README.Debian changelog.gz; do
  grep -q " \./usr/share/doc/ztg-tftp/$f$" <<<"$contents" || fail "package lacks $f"
done
desktop-file-validate /usr/share/applications/sh.ztg.tftp.desktop
ok 'installed files and launcher'

for f in /usr/bin/ztg-tftp /usr/bin/ztg-tftp-desktop; do
  caps="$(getcap "$f")"
  [[ "$caps" == *"cap_net_bind_service=ep" ]] || fail "$f has capabilities '$caps', expected only cap_net_bind_service"
done
ok 'only CAP_NET_BIND_SERVICE granted, on the two programs'
/usr/bin/ztg-tftp version | grep -q "$version" || fail 'CLI reports the wrong version'

# TFTP on port 69 as an ordinary user.
mkdir -p "$work/images" && echo "test data" >"$work/images/boot.txt" && chown -R "$user" "$work"
as_user /usr/bin/ztg-tftp serve --bind 127.0.0.1 --port 69 --for 1m "$work/images" >"$work/tftp.log" 2>&1 &
for _ in $(seq 50); do grep -q '^Listening:' "$work/tftp.log" && break; sleep 0.1; done
as_user /usr/bin/ztg-tftp get --port 69 --timeout 1 --for 15s 127.0.0.1 boot.txt "$work/download.txt" >/dev/null
cmp -s "$work/images/boot.txt" "$work/download.txt" || fail 'TFTP download differs'
pkill -u "$user" -f 'ztg-tftp serve' && wait || true
ok 'an ordinary user served TFTP on UDP 69'

# FTP mode on port 21 as an ordinary user, with its one-time credentials.
as_user /usr/bin/ztg-tftp serve --protocol ftp --accept-cleartext --bind 127.0.0.1 --for 1m "$work/images" >"$work/ftp.log" 2>&1 &
for _ in $(seq 50); do grep -q '^Listening:' "$work/ftp.log" && break; sleep 0.1; done
grep -q '^Listening: 127.0.0.1:21$' "$work/ftp.log" || fail "FTP did not listen on 21: $(cat "$work/ftp.log")"
ftp_user="$(sed -n 's/^One-time user: //p' "$work/ftp.log")"
ftp_pass="$(sed -n 's/^One-time password: //p' "$work/ftp.log")"
curl -sS --max-time 15 --netrc-file /dev/stdin "ftp://127.0.0.1:21/boot.txt" -o "$work/ftp.txt" <<<"machine 127.0.0.1 login $ftp_user password $ftp_pass"
cmp -s "$work/images/boot.txt" "$work/ftp.txt" || fail 'FTP download differs'
pkill -u "$user" -f 'ztg-tftp serve' && wait || true
ok 'an ordinary user served FTP mode on TCP 21'

# The desktop window, as an ordinary user, on a virtual display.
Xvfb :91 -screen 0 1600x1000x24 >/dev/null 2>&1 &
xvfb=$!
sleep 1
as_user env DISPLAY=:91 NO_AT_BRIDGE=1 /usr/bin/ztg-tftp-desktop >"$work/desktop.log" 2>&1 &
app=$!
found=''
for _ in $(seq 60); do
  kill -0 "$app" 2>/dev/null || fail "desktop app exited: $(cat "$work/desktop.log")"
  if DISPLAY=:91 xwininfo -root -tree | grep -q "\"ZTG TFTP $version"; then found=1; break; fi
  sleep 0.5
done
[ -n "$found" ] || fail "no window titled 'ZTG TFTP $version' within 30 s"
sleep 2
if [ -n "$shots" ] && command -v import >/dev/null; then
  mkdir -p "$shots" && DISPLAY=:91 import -window root "$shots/tftp-linux-$(dpkg --print-architecture).png"
fi
kill "$app"; wait "$app" 2>/dev/null || true
ok 'desktop window opened with the release version in its title'

DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq ztg-tftp >/dev/null
for f in /usr/bin/ztg-tftp /usr/bin/ztg-tftp-desktop /usr/share/applications/sh.ztg.tftp.desktop /usr/share/doc/ztg-tftp; do
  [ ! -e "$f" ] || fail "purge left $f"
done
ok 'purge removed everything'
echo "ZTG TFTP $version Linux package checks passed ($(dpkg --print-architecture))."
