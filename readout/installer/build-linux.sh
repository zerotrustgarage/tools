#!/bin/sh
# Builds the Linux Readout binary for the machine's own architecture (amd64 on ubuntu-24.04,
# arm64 on ubuntu-24.04-arm): WebKitGTK and GTK are linked through pkg-config, so there is no
# cross-compiling. Needs libwebkit2gtk-4.1-dev, libgtk-3-dev, librsvg2-dev and libsoup-3.0-dev,
# and npm ci at the repository root.
#
# It goes through the Tauri CLI, as scripts/ci/build-windows.sh does, so the production
# custom-protocol build embeds the frontend instead of loading it from localhost. --no-bundle:
# installer/build-deb.sh packages the binary, not Tauri's bundler.
#   readout/installer/build-linux.sh        # prints only the binary's path on stdout; logs go to stderr
set -eu
here=$(cd "$(dirname "$0")" && pwd)
app=$(cd "$here/.." && pwd)
(cd "$app/src-tauri" && "$here/../../scripts/ci/install-rust.sh") >&2
PATH="$HOME/.cargo/bin:$PATH"
cd "$app"
npx tauri build --no-bundle -- --locked >&2
exe="$app/src-tauri/target/release/ztg-readout"
file "$exe" | grep -q 'ELF 64-bit LSB pie executable' || { echo "build-linux: $exe is not a PIE ELF" >&2; exit 1; }
echo "$exe"
