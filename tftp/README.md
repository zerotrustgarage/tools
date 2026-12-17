# ZTG TFTP

A transfer tool for technicians that is a TFTP server and client at its core, with FTP and encrypted FTPS, HTTPS,
SCP and SFTP server modes for devices that support them, a desktop app for Windows and Linux, a CLI and opt-in
service mode. It provides time-boxed sessions, private upload collection, configuration findings, change tracking,
approved-image verification, Scanner allowlist import and JSON Lines audit records. The plan is in
[docs/design.md](docs/design.md) and the research behind it in [docs/research.md](docs/research.md).

TFTP has no authentication or encryption. Use it only on networks you control, never for CUI. Where the device
supports SCP, SFTP, HTTPS or FTPS, serve with that encrypted mode instead (below). FTP mode exists for devices that
can use neither; it is cleartext too, password included. A source allowlist restricts network access; it does not
identify a user.

ZTG TFTP is not FedRAMP authorized and has not been assessed or validated for CMMC. Its encrypted modes use only
FIPS 140-3 approved algorithms, through the Go Cryptographic Module in FIPS 140-3 mode (release builds link module
v1.0.0, CMVP certificate #5247). That describes the cryptography, not an authorization of the tool; whether a
transfer may carry CUI is your organization's decision under its own SSP.

## Build

Go 1.26 or later. The protocol engine uses the standard library; `golang.org/x/sys` v0.49.0 supplies platform file
permissions, locking and free-space accounting (the same pinned version as Scanner). CI uses the checksum-verified
Go 1.26.10 toolchain in `../scripts/ci/install-go.sh` on Linux.

```sh
cd tftp
go build -trimpath -o dist/ztg-tftp ./cmd/ztg-tftp
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o dist/ztg-tftp.exe ./cmd/ztg-tftp
```

Set a version with `-ldflags '-X main.version=1.0.0'`. These are console binaries; Windows builds are unsigned.
The desktop build, service setup and release workflow are described below.

## Use

Flags go before positional arguments. The server refuses uploads unless `--upload` chooses a separate drop box.
`put` sends a local file to a server that permits uploads.

```sh
ztg-tftp serve ./images
ztg-tftp serve --for 15m --bind 192.168.1.10 --allow 192.168.1.0/24 ./images
ztg-tftp serve --single-port --blksize-max 8192 ./pxe
ztg-tftp serve --upload ./collected --allow 10.20.0.0/24 ./images
ztg-tftp serve --bind :: --port 6969 ./images
ztg-tftp get 192.168.1.10 firmware.bin ./download.bin
ztg-tftp get --port 6969 --timeout 1 127.0.0.1 firmware.bin ./download.bin
ztg-tftp put --windowsize 8 192.168.1.50 firmware.bin
ztg-tftp findings ./collected
ztg-tftp version
```

Defaults:

- Read-only sessions last 60 minutes. `--for` must be positive; Ctrl+C stops active transfers too.
- The IPv4 wildcard expands to private, CGNAT, link-local and loopback interface addresses. Use `--bind ::` for
  eligible IPv6 addresses, or choose a single local IP. Public local IPs require `--allow-public`.
- Sources must match the bound interface subnets, or the explicit comma-separated `--allow` CIDRs. Other sources
  get no response. Interface scope and source subnets are a snapshot taken at session startup.
- Port 69 normally needs `CAP_NET_BIND_SERVICE` on Linux. Use a high `--port` for unprivileged testing. Windows
  Firewall must permit inbound UDP (TCP for FTP mode) for the executable on the intended private network; the CLI
  changes no firewall rules.
- Served files open through `os.Root`, after a portable name policy. Escaping symlinks, traversal, alternate data
  streams, reserved device names and non-regular files are refused. `--ignore-case` permits case-insensitive lookup
  but refuses ambiguous matches. A leading slash is removed and backslashes become slashes for PXE clients.
- Downloads commit only when complete and never overwrite an existing local destination. Temporary downloads use
  owner-only Unix permissions. The destination filesystem must support hard links for the atomic commit.

## FTP mode

For a device that cannot use TFTP, such as a FortiGate in FIPS-CC mode (`execute restore image ftp`), a session can
serve FTP instead. It is cleartext: the password and every file cross the network unencrypted. Use it only on an
isolated management link, never for CUI, and only when the device offers no encrypted option. Each session needs an
explicit acceptance of that risk, and the audit's first record names the account that accepted it.

```sh
ztg-tftp serve --protocol ftp --accept-cleartext --bind 192.168.1.10 --allow 192.168.1.99/32 ./images
ztg-tftp serve --protocol ftp --accept-cleartext --passive-ports 50000-50100 --upload ./collected ./images
```

The session prints a one-time user and password; type them into the device, for example
`execute restore image ftp FGT_100F-v7.6.4.out 192.168.1.10 ztg-ab3k9q <password>`. They exist only in memory and
stop working when the session ends. FTP listens on TCP 21 unless `--port` says otherwise. Everything else works as
in TFTP mode: read-only root, allowlist, time box, optional private drop box for `STOR`, approved-image manifests and
audit records. Deleting, renaming and creating anything is refused. Active mode connects only back to the client's
own address. FTP mode does not run as a service. See [docs/design.md](docs/design.md) section 16 for the details and
section 11 for the CMMC implications.

## Encrypted modes: FTPS, HTTPS, SCP and SFTP

Each encrypted mode replaces TFTP for a session, like FTP mode, with the same read-only root, allowlist, time box,
private drop box, approved-image manifests and audit records, and one-time credentials that exist only in memory.
No risk acceptance is needed; every encrypted session states that ZTG TFTP is not FedRAMP authorized or CMMC
validated, in the app, the CLI and each audit record.

```sh
ztg-tftp serve --protocol https --bind 192.168.1.10 --allow 192.168.1.99/32 ./images
ztg-tftp serve --protocol scp --upload ./collected ./images
ztg-tftp serve --protocol sftp ./images
ztg-tftp serve --protocol ftps --passive-ports 50000-50100 ./images
ztg-tftp serve --protocol https --cert server.pem --key server.key ./images
```

| Mode | Port | For | Notes |
| --- | --- | --- | --- |
| HTTPS | TCP 443 | Devices that download from a URL, such as FortiOS `execute restore image url` | Sign in with HTTP Basic, or put the one-time password first in the path: `https://192.168.1.10/<password>/FGT_100F-v7.6.4.out`. PUT uploads go to the drop box |
| SCP | TCP 22 | Devices with an SCP client, including FortiOS image and configuration restore | Device downloads (`scp -f`) and uploads to the drop box (`scp -t`); no shell, forwarding or recursion |
| SFTP | TCP 22 | Devices and tools with an SFTP client | Read and list, upload new files to the drop box; rename, delete and folder changes are refused |
| FTPS | TCP 21 | Devices with explicit FTPS (AUTH TLS) | TLS is required before sign-in and on every data connection; implicit FTPS is not offered |

The session prints the one-time user and password and a SHA-256 fingerprint: the certificate's for FTPS and HTTPS,
the SSH host key's for SCP and SFTP. Compare it with what the device shows before you trust the session. Each
session makes a new ECDSA P-256 certificate or host key; a device that checks certificates against its own trust
store needs `--cert` and `--key` with a certificate it trusts (ECDSA P-256 or larger, or RSA 2048 or larger). Check
which sources your device's firmware accepts, for example `execute restore image ?` on FortiOS. The SSH host key
fingerprint uses OpenSSH's `SHA256:` form. OpenSSH 9 and later need `scp -O` for SCP mode, or use SFTP mode.

FTPS ties each data connection to the signed-in control connection by requiring it to reuse that connection's TLS
session, as FileZilla, WinSCP, lftp and curl built on OpenSSL do. Clients that start a new TLS session for each data
connection, such as curl on Windows (Schannel), get `425` and an audit record with reason `tls-session-not-resumed`.
For those, start the session with `--allow-no-tls-reuse` (or the app's matching checkbox). Data connections are then
checked by source address only, so another host behind the same address could take a transfer; the session record
and each such transfer say so in the audit log. Prefer HTTPS, SCP or SFTP where the client supports them.

Cryptography is pinned to approved algorithms: TLS 1.2 or later with ECDHE and AES-GCM, and SSH with NIST-curve
ECDH, AES-CTR and HMAC-SHA2. Clients that offer only X25519, ChaCha20-Poly1305 or RSA key exchange cannot connect.
The modes refuse to start unless FIPS 140-3 mode is on. See [docs/design.md](docs/design.md) section 19.

Every request produces a completion or refusal audit record. Refusals are capped at ten records per source per
second, with suppressed counts on the next permitted record or at shutdown. A failed audit write stops the session.
Logs contain names, source addresses, negotiated numeric options, byte counts, duration, outcome and SHA-256;
they never contain file contents or peer error messages. SHA-256 and byte counts describe original local file bytes
(before netascii encoding, or after decoding). In an aborted read, they describe the prefix read by the sender,
which may include unacknowledged bytes.

Uploads add `stored_as`, finding codes, `changed_since` and a `changed` boolean when a previous copy exists.
The comparison is against the last successfully committed copy from the same source IP and normalized remote name;
it survives server restarts. A source IP is not an authenticated device identity.

By default the audit file is `<root parent>/.ztg-tftp-sessions/<session directory id>/audit.jsonl`. `--audit-dir`
chooses a directory outside the served root; an existing `audit.jsonl` is never replaced. New Unix directories and
files use modes 0700 and 0600. On Windows they inherit the selected directory's access controls.

## Upload collection and findings

The drop box and served root must be separate directory trees, including through symlinks and root aliases. All
upload access uses `os.Root`. Uploads never overwrite files and never become readable through the TFTP server.
Files and directories in the drop box use owner-only permissions: Unix modes 0600/0700 and a protected Windows
DACL granting only the current user access. Existing drop box permissions are restricted when it opens. The
filesystem must support hard links (for example NTFS on Windows) for atomic publication without replacement.

The layout is `<drop>/<UTC date>/<source IP>/<HHMMSS>-<random id>/payload/<requested name>`, with a `receipt.json`
beside `payload`. IPv6 colons become underscores in directory names; receipts keep the original IP. The extra
transaction directory avoids collisions and keeps a 255-byte filename within filesystem limits. The receipt
contains hashes, finding codes and line numbers, never configuration text or credential values. `.index/` holds
private comparison metadata, `.incoming/` holds temporary uploads, and `.lock` prevents two servers from writing
the same drop box. Stale incoming data is removed on the next exclusive open after a crash. The comparison index
is rebuilt from committed receipts at startup, including files published just before a crash.

The default upload cap is 256 MiB (`--upload-max`, bytes), enforced before acceptance when `tsize` is present and
while streaming in all cases. The default free-space floor is 1 GiB (`--free-floor`, bytes; must be positive).
Concurrent transfers reserve declared sizes, or the full cap for peers omitting `tsize`, so they cannot collectively
spend that floor. Free space is checked again on each write. Errors, size mismatches, timeouts and session shutdown
remove unfinished upload files. The final ACK is sent only after the payload and receipt are committed. A committed
file remains collected if a final ACK is lost or the session ends during the final retry window.

Configuration checks run on each upload and on `findings DROP_BOX`, which emits one JSON object per committed
receipt. Cisco IOS/IOS XE fixtures cover cleartext passwords, type 7 passwords/keys, SNMP communities, VTY Telnet,
cleartext HTTP and type 5 hashes. Smart Install is a verification finding only when a switch provisioning line is
present and `no vstack` is absent; the tool does not infer a switch from arbitrary configuration text.
Findings report rule, severity and line number, never matched values. Binary files with NUL bytes are skipped.
Scanning is capped at 16 MiB, 64 KiB per line and 1000 findings; `truncated` reports incomplete checks. Findings are
heuristics for these fixtures, not proof that a device or configuration is secure. Collected files stay until an
operator deletes them; no automatic retention or promotion is implemented.

## Protocol and limits

RFC 1350 octet and netascii, RFC 2347 negotiation, `blksize` (RFC 2348), `timeout` and 64-bit `tsize` (RFC 2349),
and `windowsize` (RFC 7440). Block numbers wrap from 65535 to 0. Unknown options are ignored; netascii omits
`tsize`, which RFC 2349 defines for octet transfers. The server supports ordinary per-transfer ports and optional
single-port operation. Binding individual local addresses keeps replies on the requested destination address in
both modes, without wildcard packet-info handling.

The block cap defaults to 1468 bytes and the window cap to 16 blocks, configurable up to 65464 and 64. The client
requests 1468-byte blocks, eight-block windows and a three-second timeout. Peers declining options use 512-byte
lockstep transfers. Partial cumulative ACKs advance the window; missing DATA is resent on timeout. Duplicate ACKs
never trigger DATA retransmission.

The server permits 64 concurrent transfers globally and eight per source, and 20 new requests per source per second.
Unacknowledged peers share a 256 KiB/s output budget. Only two retransmissions are allowed before the first ACK,
then five per stalled transfer step. An option-bearing RRQ receives only OACK until ACK 0 arrives. Source accounting
is capped at 4096 entries. Single-port mode permits one active transfer per peer UDP endpoint.

## Checks

```sh
go vet ./...
GOOS=windows GOARCH=amd64 go vet ./...
go test -race ./...
go test ./internal/wire -run '^$' -fuzz '^FuzzDecode$' -fuzztime 10s
go test ./internal/wire -run '^$' -fuzz '^FuzzOptions$' -fuzztime 10s
go test ./internal/store -run '^$' -fuzz '^FuzzName$' -fuzztime 10s
go test ./internal/xfer -run '^$' -fuzz '^FuzzNetascii$' -fuzztime 10s
go test ./internal/findings -run '^$' -fuzz '^FuzzFindings$' -fuzztime 10s
```

`.github/workflows/tftp.yml` runs those checks on GitHub-hosted Linux, installs curl, tftp-hpa and atftp for
interoperability, and cross-builds Windows and Linux for amd64 and arm64. Local tests skip external clients that are
not installed. Simulated transports cover loss, duplication, reordering, retransmission, final ACK recovery, window
boundaries, rollover, empty files and exact block multiples. A sparse file past 4 GiB checks 64-bit server `tsize`
negotiation; the default suite does not stream all 4 GiB. Real sockets cover IPv4, IPv6, both listening modes, legacy
client fallback, scope refusal, audit hashes and expiry during an active transfer.
Upload tests add concurrency, cleanup, stream and declared size caps, disk-space reservations, unchanged/changed
copies across restart, secret-free metadata and curl/tftp-hpa/atftp uploads. A GitHub-hosted Windows job executes
upload tests and checks the native owner-only DACLs, locking and atomic commits.

## Desktop app

Build the Windows desktop app and CLI with `app/build-windows.sh 0.6.0 amd64 dist/windows`
from `tftp/` (Go must be on PATH). The app uses the same pinned Wails v2 version as Scanner.
`ZTGTFTP.exe` needs Microsoft Edge WebView2 Runtime. It provides interface and folder selection,
finite sessions with Extend/Stop, live byte counts/rates and negotiated options, collected-file
findings/change status, explicit no-overwrite promotion, a get/put client, and audit export.
Closing the window cancels clients, waits for temporary download cleanup, and stops the server.
The client Browse action selects a new destination for Get and an existing source for Put.
Progress measures bytes read/written by
the engine; final audit outcomes determine transfer success. The view holds the latest 1,000 records;
audit export contains the complete session. Refresh loads the latest 1,000 collected receipts.
Promotion verifies the payload against its receipt and logs source and destination hashes.

## Linux

The desktop app and CLI also ship as Debian packages for amd64 and arm64: `ztg-tftp_X.Y.Z_amd64.deb`
and `ztg-tftp_X.Y.Z_arm64.deb`, for Ubuntu 24.04 or later and Debian 13 or later. Install with
`sudo apt install ./ztg-tftp_X.Y.Z_amd64.deb`, then start ZTG TFTP from the application menu or run
`ztg-tftp help`. The desktop app needs GTK 3 and WebKitGTK 4.1, which apt installs as dependencies.

Ports 69 and 21 are below 1024. The package's postinst grants `/usr/bin/ztg-tftp` and
`/usr/bin/ztg-tftp-desktop` only `CAP_NET_BIND_SERVICE`, the way Debian grants `ping` raw sockets,
so a technician never runs either as root. File capabilities are not inherited across `exec`, so
WebKitGTK's helper processes do not get it. `sudo setcap -r /usr/bin/ztg-tftp /usr/bin/ztg-tftp-desktop`
removes it; sessions then need a port of 1024 or higher. The package changes no firewall settings and
installs no service: allow inbound UDP 69, or TCP 21, 22 or 443 for the mode you use, in ufw or firewalld yourself, and for service mode
copy [service/ztg-tftp.service](service/ztg-tftp.service), changing `ExecStart` to `/usr/bin/ztg-tftp`.

The packages are not code-signed. Verify them against `SHA256SUMS.txt` and the release's provenance
attestation (`gh attestation verify ztg-tftp_X.Y.Z_amd64.deb --repo zerotrustgarage/tools`).

Build on the target architecture (cgo links GTK, so arm64 builds on an arm64 machine):

```sh
sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev dpkg-dev
app/build-linux.sh 0.4.0 out/linux
node ci/metadata.mjs out/linux 0.4.0 linux/amd64
installer/build-deb.sh out/linux 0.4.0 out/ztg-tftp_0.4.0_amd64.deb
sudo ci/test-linux.sh out/ztg-tftp_0.4.0_amd64.deb 0.4.0
```

`ci/test-linux.sh` runs lintian, installs the package, checks the capability, serves TFTP on 69 and FTP
mode on 21 as an ordinary user, opens the desktop window on Xvfb and purges. CI runs it on
`ubuntu-24.04` and `ubuntu-24.04-arm`.

## Approved images and Scanner import

`serve --manifest approved.json ROOT` serves only files listed by canonical relative name:

```json
{"files":{"firmware.bin":"<64 hexadecimal SHA-256 characters>"}}
```

An unlisted file or digest mismatch is refused. The first read creates a private, verified snapshot
outside the served root; subsequent reads use that immutable copy until the session ends. Changes
to the original require a new session to take effect. Allow space for snapshots of accessed images;
large first reads may require a longer client timeout while hashing. Session shutdown cancels hashing
and removes snapshots. Manifests are limited to 1 MiB and 4,096 names.

`serve --scanner scan.json ROOT` imports the CLI or desktop Scanner JSON export. Only hosts marked
`up` become individual `/32` or `/128` allowlist entries. Duplicate addresses collapse; an empty,
invalid, or oversized import fails closed. Imports are limited to 16 MiB and 4,096 reachable hosts.
Choose either `--scanner` or `--allow`; imports never silently add access to a broader allowlist.
The desktop exposes both manifest and Scanner import paths. Service JSON uses `manifest` and `scanner`.
Selecting a Scanner export disables manual networks in the desktop; clearing it restores the saved entry.
Scanner imports do not scan, identify or authenticate devices.

## Services and releases

See [service/README.md](service/README.md) for Windows SCM and systemd setup, strict JSON reload,
TLS syslog/Event Log forwarding, exact path remaps and per-MAC filename templates.

`release-tftp.yml` builds on Linux without signing credentials, rebuilds and compares the unsigned
executables, then signs the desktop app, CLI and MSI in the existing `tools-signing` environment.
The release job tests signed packages on Windows before publishing attested downloads. Releases
include an x64 MSI, portable ZIP, Linux .deb packages for amd64 and arm64 (built and tested
without a signing identity, not code-signed), CycloneDX SBOM, third-party license texts and SHA-256 sums.
The MSI adds inbound UDP (TFTP) and TCP (FTP, FTPS, HTTPS, SCP and SFTP modes) program rules on Domain and Private profiles only and removes them on
uninstall. It installs no service. The portable ZIP changes no firewall settings.
Signing and publication run only by a manual workflow dispatch from main, subject to the signing
environment's configured approvals. Local and pull-request binaries remain unsigned.
HTTP boot and ProxyDHCP are deferred by owner decision; neither listener is included.

## Updates

Use **Check for updates** in the desktop header or `ztg-tftp check-updates [--json]` in the CLI.
Checks contact GitHub only on request and open official release downloads without installing anything.
Offline errors and unpublished releases are explicit. See [../docs/updates.md](../docs/updates.md).
