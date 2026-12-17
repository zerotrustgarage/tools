#!/usr/bin/env bash
# Installs a ZTG Scanner .deb on a disposable Ubuntu machine and tests what a technician
# gets: files and launcher, no capabilities, a CLI scan as an ordinary user that finds and
# identifies a local web server, the desktop window, and a clean purge. Run as root, on the
# package's architecture, with Xvfb, python3, desktop-file-utils and x11-utils installed.
#
#   sudo scanner/ci/test-linux.sh <ztg-scanner_X.Y.Z_arch.deb> <X.Y.Z> [screenshot-dir]
set -euo pipefail

deb="$(realpath "${1:?usage: test-linux.sh <deb> <version> [screenshot-dir]}")"
version="${2:?version}"
shots="${3:-}"
user=ztg-ci
port=18080
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
as_user() { runuser -u "$user" -- env HOME="/home/$user" "$@"; }

[ "$(id -u)" = 0 ] || fail 'run as root'
dpkg -s ztg-scanner >/dev/null 2>&1 && fail 'ztg-scanner is already installed on this test machine'
id "$user" >/dev/null 2>&1 || useradd -m "$user"
work="$(mktemp -d)"
chmod 755 "$work" && chown "$user" "$work"
cleanup() {
  pkill -u "$user" -f ztg-scanner || true
  [ -n "${web:-}" ] && kill "$web" 2>/dev/null || true
  [ -n "${xvfb:-}" ] && kill "$xvfb" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

lintian --tag-display-limit 0 --fail-on error "$deb"
ok 'lintian reports no errors'
[ "$(dpkg-deb -f "$deb" Version)" = "$version" ] || fail 'package version does not match'

DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$deb" >/dev/null
for f in /usr/bin/ztg-scanner /usr/bin/ztg-scanner-desktop /usr/share/applications/sh.ztg.scanner.desktop \
  /usr/share/icons/hicolor/512x512/apps/ztg-scanner.png /usr/share/doc/ztg-scanner/copyright; do
  [ -f "$f" ] || fail "missing $f"
done
# Minimized Ubuntu images drop /usr/share/doc at install (except copyright), so check the package.
contents="$(dpkg-deb -c "$deb")"
for f in THIRD-PARTY-NOTICES.txt scanner.cdx.json README.Debian changelog.gz; do
  grep -q " \./usr/share/doc/ztg-scanner/$f$" <<<"$contents" || fail "package lacks $f"
done
desktop-file-validate /usr/share/applications/sh.ztg.scanner.desktop
ok 'installed files and launcher'

for f in /usr/bin/ztg-scanner /usr/bin/ztg-scanner-desktop; do
  [ -z "$(getcap "$f")" ] || fail "$f has capabilities: $(getcap "$f")"
  [ ! -u "$f" ] && [ ! -g "$f" ] || fail "$f is setuid or setgid"
done
ok 'no capabilities, setuid or setgid'
/usr/bin/ztg-scanner version | grep -q "$version" || fail 'CLI reports the wrong version'

# A scan as an ordinary user finds and identifies a web server on loopback.
python3 -m http.server "$port" --bind 127.0.0.1 --directory "$work" >/dev/null 2>&1 &
web=$!
for _ in $(seq 50); do (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null && break; sleep 0.1; done
as_user /usr/bin/ztg-scanner scan -json -ports "$port" -no-names -no-ssdp -no-wsd -no-ipv6 -o "$work/scan.json" 127.0.0.1 2>"$work/scan.log" ||
  fail "scan failed: $(cat "$work/scan.log")"
python3 - "$work/scan.json" "$port" <<'PY' || fail "scan did not identify the web server: $(cat "$work/scan.json")"
import json, sys
doc = json.load(open(sys.argv[1]))
host = next(h for h in doc["hosts"] if h["ip"] == "127.0.0.1")
assert host["status"] == "up", host
svc = next(s for s in host.get("services", []) if s["port"] == int(sys.argv[2]))
assert svc["name"] == "http" and svc["http"]["status"] == 200, svc
PY
if grep -q 'ICMP echo is not available' "$work/scan.log"; then icmp='without ICMP (ping sockets closed here)'; else icmp='with unprivileged ICMP'; fi
kill "$web"; wait "$web" 2>/dev/null || true; web=''
ok "an ordinary user scanned and identified a local web server, $icmp"

# The desktop window, as an ordinary user, on a virtual display.
Xvfb :93 -screen 0 1600x1000x24 >/dev/null 2>&1 &
xvfb=$!
sleep 1
as_user env DISPLAY=:93 NO_AT_BRIDGE=1 /usr/bin/ztg-scanner-desktop >"$work/desktop.log" 2>&1 &
app=$!
found=''
for _ in $(seq 60); do
  kill -0 "$app" 2>/dev/null || fail "desktop app exited: $(cat "$work/desktop.log")"
  if DISPLAY=:93 xwininfo -root -tree | grep -q "\"ZTG Scanner $version"; then found=1; break; fi
  sleep 0.5
done
[ -n "$found" ] || fail "no window titled 'ZTG Scanner $version' within 30 s"
sleep 2
if [ -n "$shots" ] && command -v import >/dev/null; then
  mkdir -p "$shots" && DISPLAY=:93 import -window root "$shots/scanner-linux-$(dpkg --print-architecture).png"
fi
kill "$app"; wait "$app" 2>/dev/null || true
ok 'desktop window opened with the release version in its title'

DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq ztg-scanner >/dev/null
for f in /usr/bin/ztg-scanner /usr/bin/ztg-scanner-desktop /usr/share/applications/sh.ztg.scanner.desktop /usr/share/doc/ztg-scanner; do
  [ ! -e "$f" ] || fail "purge left $f"
done
ok 'purge removed everything'
echo "ZTG Scanner $version Linux package checks passed ($(dpkg --print-architecture))."
