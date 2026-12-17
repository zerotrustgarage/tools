#!/usr/bin/env bash
# Installs a ZTG Readout .deb on a disposable Ubuntu machine and tests what a reader gets:
# files, launcher and Markdown association, the window as an ordinary user with no file and
# with a Markdown file, and a clean purge. Run as root on the package's architecture, with
# Xvfb, x11-utils and desktop-file-utils installed.
#
#   sudo readout/installer/test-linux.sh <ztg-readout_X.Y.Z_arch.deb> <X.Y.Z> <sample.md> [screenshot-dir]
set -euo pipefail

deb="$(realpath "${1:?usage: test-linux.sh <deb> <version> <sample.md> [screenshot-dir]}")"
version="${2:?version}"
sample="$(realpath "${3:?sample.md}")"
shots="${4:-}"
user=ztg-ci
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }
as_user() { runuser -u "$user" -- env HOME="/home/$user" "$@"; }

[ "$(id -u)" = 0 ] || fail 'run as root'
dpkg -s ztg-readout >/dev/null 2>&1 && fail 'ztg-readout is already installed on this test machine'
id "$user" >/dev/null 2>&1 || useradd -m "$user"
work="$(mktemp -d)"
chmod 755 "$work"
cleanup() {
  pkill -u "$user" -f ztg-readout || true
  [ -n "${xvfb:-}" ] && kill "$xvfb" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

lintian --tag-display-limit 0 --fail-on error "$deb"
ok 'lintian reports no errors'
[ "$(dpkg-deb -f "$deb" Version)" = "$version" ] || fail 'package version does not match'
contents="$(dpkg-deb -c "$deb")"
grep -q ' \./usr/share/doc/ztg-readout/THIRD-PARTY-NOTICES.txt$' <<<"$contents" || fail 'package lacks notices'

DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$deb" >/dev/null
for f in /usr/bin/ztg-readout /usr/share/applications/sh.ztg.readout.desktop \
  /usr/share/icons/hicolor/512x512/apps/ztg-readout.png /usr/share/doc/ztg-readout/copyright; do
  [ -f "$f" ] || fail "missing $f"
done
desktop-file-validate /usr/share/applications/sh.ztg.readout.desktop
grep -q '^MimeType=text/markdown;' /usr/share/applications/sh.ztg.readout.desktop || fail 'launcher does not claim Markdown'
[ -z "$(getcap /usr/bin/ztg-readout)" ] || fail 'ztg-readout must have no file capabilities'
ok 'installed files, launcher and Markdown association; no capabilities'

Xvfb :92 -screen 0 1600x1000x24 >/dev/null 2>&1 &
xvfb=$!
sleep 1
cp "$sample" "$work/sample.md" && chown -R "$user" "$work"

# launch <label> <expected title> [file]
launch() {
  local label="$1" expect="$2"
  shift 2
  as_user env DISPLAY=:92 NO_AT_BRIDGE=1 /usr/bin/ztg-readout "$@" >"$work/app.log" 2>&1 &
  local app=$! found='' start=$SECONDS
  while [ $((SECONDS - start)) -lt 60 ]; do
    kill -0 "$app" 2>/dev/null || fail "$label: the app exited: $(cat "$work/app.log")"
    if DISPLAY=:92 xwininfo -root -tree | grep -qF "\"$expect\""; then found=1; break; fi
    sleep 0.5
  done
  [ -n "$found" ] || fail "$label: no window titled '$expect' within 60 s"
  ok "$label: window '$expect' after $((SECONDS - start)) s"
  sleep 2
  if [ -n "$shots" ] && command -v import >/dev/null; then
    mkdir -p "$shots" && DISPLAY=:92 import -window root "$shots/readout-linux-$(dpkg --print-architecture)-$label.png"
  fi
  kill "$app"; wait "$app" 2>/dev/null || true
}
launch launch 'Untitled.md - ZTG Readout'
launch open-file 'sample.md - ZTG Readout' "$work/sample.md"
cmp -s "$sample" "$work/sample.md" || fail 'opening a document changed it'
ok 'opening a document left it byte for byte unchanged'

DEBIAN_FRONTEND=noninteractive apt-get purge -y -qq ztg-readout >/dev/null
for f in /usr/bin/ztg-readout /usr/share/applications/sh.ztg.readout.desktop /usr/share/doc/ztg-readout; do
  [ ! -e "$f" ] || fail "purge left $f"
done
ok 'purge removed everything'
echo "ZTG Readout $version Linux package checks passed ($(dpkg --print-architecture))."
