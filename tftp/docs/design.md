# ZTG TFTP: design

Status (December 15, 2026): T1 and T2 merged. T3 to T5 and the approved T6 features are implemented. T7 (FTP mode,
section 16) is merged and ships in 0.4.0; T8 (HTTPS) and T9 (SCP) are planned (section 17). The market research is in [research.md](research.md);
section numbers below refer to that document as "R" (R5 is its list of gaps).

## 1. Purpose

ZTG TFTP is a TFTP server and client for technicians: serve a firmware image, a boot file or phone configurations,
or collect device configurations, for the length of a job. It replaces Tftpd64, SolarWinds TFTP Server and similar
third-party binaries in ZTG and client environments with a tool whose source, build chain and signing ZTG owns.

It is built for the job-shaped use of TFTP (start, move files, stop) first, and for an unattended service second.

## 2. Principles

These are requirements, not preferences. Each answers a failure in R3 and R4.

1. Read-only by default. A server started with no write options accepts no WRQ. Writes are opt-in, go only to a
   drop box separate from the served root, never overwrite, and are never served until a person promotes them.
2. Contained by construction. Every file access goes through `os.Root`, which refuses `..` and symlinks that leave
   the root. A name policy runs first (section 5). No path is ever checked by filtering strings (R4, CVE-2006-1951).
3. Scope guard. The server listens only on private (RFC 1918), CGNAT, link-local, unique local and loopback
   addresses unless the technician passes `--allow-public`. A wildcard bind expands to the eligible addresses only.
   Requests from outside the allowlist (default: the subnets of the bound addresses) get no reply, so a refused
   request cannot be used for reflection.
4. Time-boxed. An interactive session stops after a fixed time (default 60 minutes; `--for`), and the GUI shows the
   time left. Running indefinitely is a service-mode setting made in a configuration file, never a default (CM.L2-3.4.7).
5. Bounded. Retransmissions, concurrent transfers (global and per source), new transfers per second per source,
   upload size and the traffic sent to peers that have never acknowledged anything are all capped (section 6).
6. Accountable. Every request, served or refused, produces an audit record: source, file, direction, options, bytes,
   SHA-256, duration, outcome. File contents and anything a finding detects as a secret are never logged.
7. Honest about the protocol. TFTP has no authentication and no encryption. The allowlist is access control, not
   identity. The tool says so in its help, its GUI and its audit records, and does not imply it can carry CUI.
   FTP mode (section 16) sends its password and files in cleartext. It says so before a session can start, needs an
   explicit acceptance of that risk for each session, and records who accepted it.
8. Memory-safe and fuzzed. Go, with native fuzz targets on every decoder that unauthenticated packets reach.
9. Clean room and few dependencies. Written from the RFCs. Standard library first; `golang.org/x/sys` and
   `golang.org/x/net` where the platform requires them; Wails for the desktop app, as in ZTG Scanner.
10. One job. No DHCP, DNS, SNTP or syslog server bundled (R3, Tftpd64): a rogue DHCP server on a client LAN is an
    outage, and every extra listener is attack surface. FTP mode is not a bundled service: it is the same job (move
    a file to or from a device) for devices that cannot use TFTP, and a session serves TFTP or FTP, never both
    (owner decision, section 17).

## 3. Protocol support

| Feature | Server | Client | Notes |
| --- | --- | --- | --- |
| RFC 1350 `octet` | Yes | Yes | |
| RFC 1350 `netascii` | Yes | Yes | CR LF and CR NUL translation; `mail` mode is refused (obsolete) |
| RFC 1123 Sorcerer's Apprentice fix | Yes | Yes | DATA is retransmitted only on timeout, never because of a duplicate ACK |
| RFC 2347 option negotiation | Yes | Yes | Unknown options are ignored, as the RFC requires |
| RFC 2348 `blksize` | 8 to 65,464 | Yes | Server cap configurable; the client defaults to 1,468 (no fragmentation on a 1,500 MTU) |
| RFC 2349 `timeout`, `tsize` | Yes | Yes | `tsize` on a WRQ is checked against the upload cap and free space before any data is accepted |
| RFC 7440 `windowsize` | Yes | Yes | Server cap configurable (default 16); a lost block restarts the window from that block |
| Block number rollover | Wraps to 0 | Wraps to 0 | No RFC specifies it; 0 is what curl and tftp-hpa expect (R2). Files past 4 GiB need `tsize` larger than 32 bits, which the option text allows |
| Single-port mode | Optional | n/a | All transfers answered from port 69 for firewalls and NAT that cannot follow TFTP's per-transfer ports; replies leave from the address the request arrived on (`IP_PKTINFO`, `IPV6_PKTINFO`) |
| IPv6 | Yes | Yes | |
| RFC 2090 multicast | No | No | Experimental, rarely supported; revisit only with a client that needs it |

The protocol engine is written here rather than taken from `github.com/pin/tftp/v3`, which has no `windowsize`, only
server-side `tsize`, and no hooks for the limits in section 6 (R3). The engine is the security boundary, it is small
(an estimated two to three thousand lines with tests), and owning it is the point of the tool.

## 4. Architecture

```
cmd/ztg-tftp        CLI: serve, get, put, findings, version
internal/wire       packet encode and decode, option parsing (fuzzed)
internal/xfer       transfer state machines for both directions, windowing, retransmission, rollover
internal/server     listeners, demultiplexing, single-port mode, session clock
internal/client     get and put
internal/store      os.Root-backed served root and drop box, name policy, atomic upload commit
internal/policy     scope guard, source allowlist, rate limits, unverified-peer budget
internal/audit      JSON Lines audit log; syslog and Windows Event Log forwarding (T4)
internal/findings   secret and hygiene checks on collected configurations (T2)
app/                desktop app (separate Go module, as in ZTG Scanner)
```

The transfer state machines take a clock and a packet transport as interfaces, so tests drive them through loss,
duplication, reordering and delay without real sockets or sleeps.

## 5. File access

Name policy, applied to every requested name before `os.Root` sees it. A rejected name gets TFTP error 2 (access
violation) and an audit record with the reason:

- Backslashes become slashes (Windows clients and PXE loaders send both); a leading slash is dropped, so `/pxelinux.0`
  and `pxelinux.0` are the same file.
- Rejected: empty names, `.` or `..` components, drive letters, UNC prefixes, NUL and other control characters, `:`
  anywhere (blocks NTFS alternate data streams), Windows reserved device names in any component and with any
  extension (`CON`, `PRN`, `AUX`, `NUL`, `COM1` to `COM9`, `LPT1` to `LPT9`, `CONIN$`, `CONOUT$`), components ending in a dot or space,
  components over 255 bytes and names over 1,024 bytes.
- Optional case-insensitive lookup for clients that request `PXELINUX.0` from a Linux host.

Then:

- Reads open through `os.Root` on the served root. Directories, devices and other non-regular files are refused.
- Writes open through `os.Root` on the drop box with exclusive create on a temporary name, are hashed as they stream,
  and are renamed into place only when the transfer completes. A failed or abandoned upload leaves nothing behind.
- Drop box layout: `<drop box>/<YYYY-MM-DD>/<source address>/<HHMMSS>-<name>`. Two uploads of the same name never
  collide, and nothing can overwrite a served file.
- The drop box may not be inside the served root, and the served root may not be inside the drop box; the server
  refuses to start otherwise.
- Created files and folders are owner-only (mode 0600 and 0700 on Linux; an owner-only DACL on Windows), because
  collected configurations hold credentials (R4).
- Requires Go 1.24.3 or later (CVE-2025-22873 in `os.Root`); the repository uses Go 1.26, as ZTG Scanner does.

## 6. Limits and amplification

TFTP reflection works because a ten-byte RRQ with a spoofed source makes a server send a full DATA block, then
retransmit it several times (R4). The defenses, all on by default:

| Control | Default | Effect |
| --- | --- | --- |
| Scope guard and allowlist (principle 3) | Bound subnets | Out-of-scope sources get no reply at all |
| Retransmissions before any ACK from the peer | 2 | Caps what one spoofed RRQ can produce |
| Retransmissions after the peer has ACKed | 5 | Ordinary loss recovery |
| Unverified-peer budget | 256 KiB/s across all peers | Total bytes sent to peers that have not yet ACKed anything; requests beyond it wait or are dropped |
| New transfers per source | 20 per second | |
| Concurrent transfers | 64 total, 8 per source | Error 0 ("server busy") beyond them |
| Upload size | 256 MiB | Checked against `tsize` up front and enforced while streaming |
| Drop box free space floor | 1 GiB | WRQ refused with error 3 (disk full) below it |
| Refusal audit records | 10 per second per source, then one summary | A flood cannot fill the disk with log lines |

With options, the server answers with an OACK and waits for ACK 0 before sending data, so an option-bearing RRQ is
only reflected as a small OACK.

## 7. Audit record

JSON Lines, one record per request, written to the session folder (and forwarded in T4):

```json
{"time":"2026-10-22T14:03:11.204Z","session":"ses_01HZX...","transfer":"xfr_01HZX...","op":"read",
 "source":"10.20.0.31:49152","local":"10.20.0.5:69","name":"c9300-universalk9.17.12.04.SPA.bin",
 "options":{"blksize":1468,"windowsize":8,"tsize":1324998656},"bytes":1324998656,
 "sha256":"9f2c...","duration_ms":41230,"result":"complete"}
```

`result` is one of `complete`, `refused`, `peer-error`, `timeout`, `aborted`; refusals carry `reason` (for example
`outside-allowlist`, `name-policy`, `write-disabled`, `too-large`, `rate-limited`). Uploads add `stored_as` and, after
T2, `findings` (codes only, never values) and `changed_since` (the previous upload from the same source and name).

## 8. Interface

Planned CLI (T1 and T2):

```
ztg-tftp serve ./images                                   # read-only, 60 minutes, private addresses only
ztg-tftp serve --for 15m --bind 192.168.1.10 ./images
ztg-tftp serve --upload ./collected --allow 10.20.0.0/24 ./images
ztg-tftp serve --single-port --blksize-max 8192 ./pxe
ztg-tftp get 192.168.1.1 startup-config
ztg-tftp put --windowsize 8 192.168.1.50 firmware.bin
ztg-tftp findings ./collected                             # rescan collected configs
```

Port 69 and privileges:

- Windows has no privileged ports, but Windows Defender Firewall blocks inbound UDP for a new program, and a standard
  user cannot approve the prompt. The MSI (T5) adds an inbound rule for the program on the Domain and Private
  profiles only, never Public. The portable build detects a blocked firewall and tells the technician what to ask
  for, rather than failing silently.
- Linux needs `CAP_NET_BIND_SERVICE` (the systemd unit grants it as an ambient capability) or a lowered
  `net.ipv4.ip_unprivileged_port_start`. `--port` allows a high port for testing.

## 9. Collected configuration findings (T2)

Collecting a configuration is the moment to tell the technician what is wrong with it. Checks run on every upload in
the drop box and on demand (`findings`). Findings name the rule and line number, never the value.

| Code | Severity | Condition (Cisco IOS and IOS XE first; other vendors by fixture) |
| --- | --- | --- |
| `cleartext-password` | high | `password 0`, `enable password`, or a `username ... password` line without a hashed type |
| `reversible-password` | high | Type 7 passwords or keys (reversible encoding, not a hash) |
| `snmp-community` | medium | SNMPv1 or v2c community configured (the access path in AA26-194A, R4) |
| `smart-install` | high | Smart Install not disabled (no `no vstack` line) on a switch platform; reported as "verify" because the default differs by release (CVE-2018-0171, in CISA's Known Exploited Vulnerabilities catalog) |
| `telnet` | medium | `transport input telnet` or `all` on VTY lines |
| `http-cleartext` | medium | `ip http server` enabled |
| `weak-hash` | low | Type 5 (MD5) secrets where type 8 or 9 is available |

Also in T2: each upload is compared with the previous one from the same source and name, and the audit record says
whether it changed, which turns a config backup run into evidence for CM.L2-3.4.3 (change tracking).

## 10. Desktop app (T3)

The same engine in a Wails v2 window, following ZTG Scanner's model (bound methods with no Wails imports, tested on
any platform; plain HTML, CSS and JavaScript; `textContent` only, because file names are client-supplied text; a
Content-Security-Policy with no inline script; UI tests in headless Chromium against a binding mock).

- Start panel: served folder, optional drop box, interface picker from local addresses, allowlist, session length.
- Live transfers: name, peer, direction, progress, rate, negotiated options; refused requests with reasons.
- Session timer with extend and stop; the server stops when the window closes.
- Collected files with findings and change status; promote a collected file into the served root (copies it,
  recording both hashes).
- Built-in client panel for get and put tests (Windows has no TFTP client by default, R5 item 9).
- Export the session's audit log.
- The ZTG palette from `design-tokens.json`; T3 adds the stylesheet to `scripts/ci/check-palette.mjs`
  (repository rule 6).

## 11. Compliance mapping

NIST SP 800-171 Rev 2, as CMMC 2.0 Level 2 uses it. ZTG TFTP supports these practices; it is not an assessment of
them, and TFTP itself cannot meet SC.L2-3.13.8.

| Practice | How the tool supports it |
| --- | --- |
| CM.L2-3.4.6, CM.L2-3.4.7 | Time-boxed sessions; read-only default; no bundled services |
| AU.L2-3.3.1, AU.L2-3.3.2 | Audit record of every request with hash and outcome; traceable to a source address and the technician who ran the session, not to a TFTP user (the protocol has none) |
| CM.L2-3.4.1, CM.L2-3.4.3 | Collected configurations with hashes and change status |
| SC.L2-3.13.1 | Scope guard; no public listening by default |
| AC.L1-3.1.1 | Source allowlist (network-level restriction, not authentication) |
| SI.L1-3.14.1 | Firmware delivery recorded with SHA-256, so an upgrade can be tied to an exact image |

FTP mode cannot meet SC.L2-3.13.8 either, and because its one-time password crosses the network in cleartext, it
conflicts with IA.L2-3.5.10 (transmit only cryptographically protected passwords). Use it only for files that are not
CUI, on an isolated management link, when the device offers no encrypted option. Treat each use as a documented risk
acceptance: the audit's first record names the account that accepted it, and an organization that uses FTP mode
inside its assessment scope should say so in its SSP or POA&M. The one-time credential limits the exposure to one
session; it does not make the password protected.

## 12. Testing

- Transfer state machines under a simulated transport: loss, duplication, reordering, delay, the Sorcerer's Apprentice
  case, a peer that vanishes mid-window, and an ERROR at every step.
- Boundaries: empty file; a file that is an exact multiple of the block size (needs a final empty DATA); exactly
  65,535 and 65,536 blocks (rollover); a sparse file past 4 GiB.
- Fuzz targets: packet decode, option parsing, the name policy (with a property check that nothing accepted resolves
  outside the root) and the config findings parser.
- Amplification test: bytes sent per spoofed RRQ, with and without options, stay under the section 6 bound.
- Interoperability in CI against curl (`tftp://`, `--tftp-blksize`, `--tftp-no-options`) and the tftp-hpa and atftp
  clients where the runner has them, as ZTG Scanner tests SNMPv3 against net-snmp.
- FTP mode (T7): fuzz targets for the control-line parser and the PORT and EPRT address parsers; session tests over
  real sockets for login, lockout, navigation, listings, downloads in both types, refused change commands, uploads to
  the drop box and the size cap, the allowlist, active-mode restrictions and session end; curl interoperability over
  EPSV, PASV and active mode; and checks that no password reaches the audit log.

## 13. Slices

| Slice | What | Status |
| --- | --- | --- |
| T1 | Protocol engine (section 3), read-only server, client `get` and `put`, scope guard, allowlist, limits, name policy, audit log, fuzzing, interop tests, CI workflow `tftp.yml` | Merged |
| T2 | Uploads: drop box, atomic commit, owner-only files, upload caps, findings on collected configs, change status | Merged |
| T3 | Windows desktop app (section 10) | Implemented |
| T4 | Service mode: Windows service and systemd unit, JSON configuration file with reload, syslog (RFC 5424, TCP with TLS) and Windows Event Log forwarding, path remap rules, per-MAC templated files for phone provisioning | Implemented |
| T5 | Packaging and trust: Authenticode signing through `scripts/signing/`, MSI with the scoped firewall rule, portable ZIP, SBOM, `release-tftp.yml` with provenance attestation | Implemented |
| T6 | Approved-image SHA-256 manifests and Scanner JSON allowlist import. HTTP boot and ProxyDHCP are deferred by owner decision. | Implemented |
| T7 | FTP server mode (section 16): protocol switch in the CLI and desktop app, one-time credentials, cleartext risk acceptance, TCP firewall rules | Merged; ships in 0.4.0 |
| T8 | HTTPS server mode for devices that download images from a URL (FortiOS `execute restore image url`), per-session certificate, standard library only | Implemented; ships in 0.6.0 (section 19) |
| T9 | SCP server mode, which also covers configuration restore; `golang.org/x/crypto/ssh` | Implemented; ships in 0.6.0 (section 19) |
| T10 | Linux desktop app and Debian packages for amd64 and arm64 (section 18) | Merged; ships in 0.5.0 |
| T11 | SFTP server mode on the T9 SSH engine (section 19) | Implemented; ships in 0.6.0 |
| T12 | FTPS server mode, explicit TLS on the FTP engine (section 19) | Implemented; ships in 0.6.0 |

Each slice is reviewed before the next starts.

T1 implementation notes: wildcard binds expand to individual addresses (IPv4 by default, IPv6 with `--bind ::`),
so single-port replies use the destination interface without packet-info socket options. The configurable window
cap is bounded at 64 blocks. Netascii does not negotiate octet-only `tsize`.
The implementation follows the proposed name, own engine and 60-minute default; T6 scope and retention are resolved in section 15.
The README describes the implemented flags, limits and test coverage.

T2 implementation notes: uploads are staged privately and published without replacement using `os.Root.Link`,
before the final ACK. The layout is `<date>/<source>/<HHMMSS>-<random id>/payload/<requested name>` with a receipt
beside the payload; this keeps long requested components within filesystem limits and prevents collisions. Receipt
metadata and a private index provide change comparisons across restarts. A process lock serializes drop box ownership.
Unix modes and a protected owner-only Windows DACL restrict collected files. Declared sizes (or the cap when absent)
reserve free space across concurrent transfers. The findings parser is bounded and fuzzed; incomplete scans say so.

## 14. Not in scope

- DHCP, DNS, SNTP or syslog servers (principle 10). T6's proxyDHCP never assigns addresses.
- Nonstandard authentication or encryption bolted onto TFTP. Clients would not support it. Where a device supports
  SCP, SFTP, HTTPS or FTPS, the technician should serve with that encrypted mode instead (section 19), and the app,
  CLI and documentation say so.
- Internet-facing service, and any use with CUI.
- Credential storage of any kind. FTP mode's one-time credentials live only in memory for one session.
- FTP in service mode: an unattended FTP server would need a stored password.
- Implicit FTPS (a TLS-only port, usually 990). Explicit FTPS is offered (section 19).
- A compliance claim for the tool. Encrypted modes use FIPS 140-3 approved cryptography, but ZTG TFTP is not FedRAMP
  authorized and has not been assessed or validated for CMMC, and it says so wherever they appear (section 19).
- Cloud reporting. Audit logs and collected files stay where the technician puts them.

## 15. Owner decisions (October 22, 2026)

- Keep ZTG TFTP, the owned protocol engine and 60-minute interactive sessions with Extend.
- Keep collected configurations until explicitly deleted. No automatic retention or deletion.
- Defer HTTP boot and ProxyDHCP.
- Include approved-image SHA-256 manifests and allowlist import from Scanner JSON exports.
- Implement the remaining desktop, service and release packaging steps.

T6 now includes only the approved-image manifest and Scanner import. The implementation uses
immutable verified snapshots so a served file cannot change between digest approval and transfer.

## 16. FTP mode (T7)

A session serves TFTP or FTP; the technician chooses before starting (`serve --protocol ftp`, or the Protocol
selector in the desktop app). FTP mode is for devices that cannot use TFTP, such as a FortiGate in FIPS-CC mode
(section 17). Written from RFC 959, RFC 2428, RFC 2577 and RFC 3659; no code from other FTP servers.

What it shares with TFTP: the scope guard and allowlist (principle 3: a source outside it gets its connection
closed with no banner), the read-only root through `os.Root` and the name policy, approved-image manifests, the
private drop box and its caps, findings and change status on uploads, the time-boxed session with Extend, the
per-source connection and refusal limits (section 6) and the audit log.

Start conditions:

- Explicit risk acceptance for each session: `--accept-cleartext` in the CLI, or a checkbox in the desktop app that is
  cleared after every start. Without it the session does not start, and the warning says why.
- One-time credentials: a user name (`ztg-` and six characters) and a 20-character password (about 116 bits) from
  `crypto/rand`, generated at start, shown to the technician, held only in memory, and refused once the session ends.
  Neither is ever written to disk or to the audit log. A device that takes the password on its command line (FortiOS
  does) may keep it in its own CLI history; it stops working when the session ends.
- Interactive only: service mode refuses FTP.

Protocol behavior:

| Area | Behavior |
| --- | --- |
| Login | `USER` and `PASS` compared as SHA-256 digests in constant time; one second delay after a failure; the connection closes after three failures; 60 seconds to log in |
| Transfers | `RETR` from the served root; `STOR` only into the drop box (never the served root, never an overwrite), refused when uploads are off. `TYPE A` is accepted but files are sent unchanged (no line-ending translation), as firmware needs. Stream mode and file structure only; no resume (`REST` other than 0) |
| Listings | `LIST` and `NLST` show regular files and folders only; links, devices and names the policy refuses are hidden. With a manifest, only approved files and the folders that lead to them exist |
| Navigation | `CWD`, `CDUP` and `PWD` within the served root; `..` never climbs above it |
| Change commands | `DELE`, `RMD`, `MKD`, `RNFR`, `RNTO`, `APPE`, `STOU` and `SITE` are refused and audited |
| Data connections | Passive (`PASV`, `EPSV`) on the control connection's local address, optionally from a fixed port range (`--passive-ports`) for firewalls; the data peer must be the control peer's IP. Active (`PORT`, `EPRT`) only to the control peer's own IP and a port of 1024 or more (RFC 2577), so the server cannot be used to reach a third host |
| Encryption | None. `AUTH TLS` and the other RFC 2228 and RFC 4217 commands answer 502 |
| Limits | 1100-byte control lines, five minutes idle, 30 seconds to open a data connection, 60 seconds idle on one; session end closes every connection with 421 |

Audit: the first record is the acceptance (`op` `session`, `reason` `cleartext-risk-accepted`, with the accepting
account and the one-time user name). Logins, transfers, listings, refused change commands and refused active-mode
addresses are recorded; navigation and status commands are not. Every record carries the FTP protocol label
("cleartext; credentials and files are not encrypted; never use for CUI").

Windows firewall: the MSI adds an inbound TCP program rule beside each existing UDP rule, on the Domain and Private
profiles only. The UDP rule keeps its original name, so older uninstallers still remove it.

## 17. Owner decisions (December 15, 2026)

The owner asked for a way to send a firmware image to FortiGate appliances in FIPS-CC mode, where TFTP is not
available, and chose:

- Alternate protocols inside ZTG TFTP rather than a separate tool, one protocol per session.
- FTP mode with a clear cleartext warning and an explicit acceptance of the risk (T7, this slice).
- HTTPS mode (T8) and SCP mode (T9), each a later slice reviewed on its own.
- One-time session credentials for every protocol that signs in.

Research behind the choice (December 15, 2026). The FortiOS 8.0.0 CLI reference lists `ftp`, `tftp`, `scp`, `url`
(HTTP or HTTPS, with an optional client certificate for mutual TLS), `usb`, `management-station` and `flash` as
sources for `execute restore image`, and `ftp`, `scp`, `tftp` and `usb` for `execute restore config`. It lists no
SFTP or FTPS option for either; `sftp` appears only for configuration backup. HTTPS and SCP are therefore the
encrypted ways to deliver an image to FortiOS. The Fortinet documents reviewed (the `config system fips-cc`
reference and the FIPS-CC enablement article) do not list which transfer protocols FIPS-CC mode disables; the
statement that TFTP is unavailable comes from the owner's devices. Before relying on it in an SSP, confirm on the
device with `execute restore image ?`, which lists the sources that build accepts.

Sources: FortiOS 8.0.0 CLI reference, `execute restore` and `execute backup`
(docs.fortinet.com/document/fortigate/8.0.0/cli-reference/150608926/execute-restore and
docs.fortinet.com/document/fortigate/8.0.0/cli-reference/229031989/execute-backup); `config system fips-cc`
(docs.fortinet.com/document/fortigate/7.2.4/cli-reference/118620/config-system-fips-cc); Fortinet Community,
"Technical Tip: How to enable FIPS-CC mode" (community.fortinet.com/fortigate-3/technical-tip-how-to-enable-fips-cc-mode-98314).

## 18. Linux desktop and packages (T10)

Owner decision (December 17, 2026): every ZTG tool gets a Linux installer as a full desktop app, packaged as
`.deb` for amd64 and arm64, trusted through build provenance attestations rather than a new signing key. TFTP
is the first slice.

- The desktop app is the same Wails v2 window and frontend, linked to GTK 3 and WebKitGTK 4.1 through cgo
  (`webkit2_41` build tag). `main_desktop.go` is shared; `options_windows.go` and `options_linux.go` hold the
  platform window options. The app reports its platform so the window words paths (`/srv/tftp`) and firewall
  advice (ufw, firewalld) for Linux.
- cgo means no cross-compilation: each architecture builds on its own GitHub-hosted runner (`ubuntu-24.04`,
  `ubuntu-24.04-arm`). The CLI stays pure Go and statically linked.
- Privileged ports: the postinst grants `CAP_NET_BIND_SERVICE` to the two programs only. Nothing runs as root,
  no other capability is granted, and file capabilities do not pass to WebKitGTK's helper processes.
  Principle 3 (scope guard) and every other limit are unchanged; the capability only removes the need for root.
- Like the MSI, the package installs no service and changes no firewall. The systemd unit in `service/` stays
  a manual, documented step.
- Trust: no code signature. `SHA256SUMS.txt` lists the packages, and the release's provenance attestation covers
  them. Linux packages are built and tested in their own release jobs with no signing identity.
- `Depends` comes from `dpkg-shlibdeps` on the desktop binary (t64 library names), so packages target Ubuntu
  24.04 or later and Debian 13 or later. Packages are reproducible for a given commit and `SOURCE_DATE_EPOCH`.
- Check for updates is unchanged: it opens the release page, which carries the Windows and Linux downloads.

## 19. Encrypted transfer modes (T8, T9, T11, T12)

Owner decision (December 17, 2026): ZTG TFTP becomes a transfer tool that is good at TFTP at its core and offers
secure alternatives where a device supports them. HTTPS (T8), SCP (T9), SFTP (T11) and FTPS (T12) are built
together, beside TFTP and FTP, one protocol per session. The owner is not pursuing a compliance claim for the
tool: every encrypted mode carries a standing notice that ZTG TFTP is not FedRAMP authorized and has not been
assessed or validated for CMMC, while it runs FIPS 140-3 approved cryptography. This supersedes the earlier
exclusions of FTPS and SFTP in section 14.

What every encrypted mode shares with FTP mode (section 16): the scope guard and allowlist checked before the
first byte (principle 3), the read-only root through `os.Root` and the name policy, approved-image manifests,
the private drop box with its caps, findings and change status, time-boxed sessions with Extend, per-source
connection and refusal limits, one-time credentials held only in memory, interactive only (service mode refuses
them), and the audit log. What differs: no cleartext risk acceptance (the CLI refuses `--accept-cleartext` for
them), and the first audit record has reason `encrypted-session` with the certificate or host key fingerprint and
the Go Cryptographic Module version. Every record's protocol label reads "<protocol>: encrypted with FIPS 140-3
approved algorithms; ZTG TFTP is not FedRAMP authorized or CMMC validated".

FIPS 140-3 (verified December 17, 2026 against go.dev/doc/security/fips140):

- Release builds set `GOFIPS140=v1.0.0`, which links Go Cryptographic Module v1.0.0 (CMVP certificate #5247,
  CAVP A6650) and runs it in FIPS 140-3 mode. Module v1.26.0 (certificate #5581) needs Go 1.26.12 or later; the
  repository pins Go 1.26.10, so moving to it is a toolchain update. CI checks each CLI binary's build settings.
- `godebug fips140=on` in `go.mod` and `app/fips.go` keep development builds and tests in FIPS 140-3 mode with the
  module from the Go tree, which is not the certified one; the app and CLI show which version runs. Encrypted modes
  refuse to start unless FIPS 140-3 mode is on.
- Algorithms are pinned rather than left to library defaults. TLS: 1.2 or later; TLS 1.2 suites are ECDHE with
  AES-GCM only; key exchange P-256 or P-384. SSH: key exchange ecdh-sha2-nistp256/384/521, ciphers aes128/192/256-ctr,
  MACs hmac-sha2-256/512 (ETM preferred), host key ECDSA P-256. This leaves out X25519, ChaCha20-Poly1305 and the
  hybrid ML-KEM key exchange that x/crypto/ssh keeps in fips140=on mode, and SSH's AES-GCM, whose nonce handling
  x/crypto has not yet moved to the module's approved API.
- CI also runs the encrypted-mode tests under `GODEBUG=fips140=only`, which makes any non-approved algorithm fail.
  Go documents that setting as for testing only, so releases do not ship with it.

Certificates and keys. FTPS and HTTPS present a new ECDSA P-256 certificate per session (self-signed, valid for
the bound addresses until an hour after the session can end), or the technician's PEM certificate and key
(`--cert` and `--key`, or the app's certificate fields), which must be ECDSA P-256 or larger or RSA of 2048 bits or
more. SCP and SFTP use a new ECDSA P-256 host key per session. The app and CLI show the SHA-256 fingerprint, which
the technician compares with what the device shows. A device that validates certificates against its own trust
store needs the technician's certificate; whether a given FortiOS build does for `execute restore image url` must be
confirmed on the device.

| Mode | Default port | Behavior |
| --- | --- | --- |
| HTTPS (T8) | TCP 443 | HTTP/1.1 only, standard library. Every request signs in with HTTP Basic or with the one-time password as the first path segment (`https://host/<password>/image.out`) for device CLIs that take only a URL. GET and HEAD serve from the root; PUT goes to the drop box when uploads are on; other methods 405. No listings, ranges, redirects or cookies. Repeated failed sign-ins lock out the source for the session |
| SCP (T9) | TCP 22 | SSH with password sign-in only, three attempts. Only `scp -f` (device downloads) and `scp -t` (device uploads to the drop box) exec requests; no shell, pty, forwarding or recursion (`-r`) |
| SFTP (T11) | TCP 22 | The same SSH server with only the `sftp` subsystem. A written subset of SFTP version 3: read files and folders, upload new files to the drop box with sequential writes; change operations (rename, remove, mkdir, setstat, links) refused. Packet, read and handle limits bound memory |
| FTPS (T12) | TCP 21 | Explicit FTPS (RFC 4217) on the FTP engine. AUTH TLS is required before USER, and PBSZ 0 with PROT P before any transfer or listing; PROT C and CCC are refused; commands pipelined behind AUTH TLS close the connection. Data connections run TLS after the 150 reply. Implicit FTPS is not offered |

HTTPS details. Sign-in is checked on every request; a successful one is audited once per connection with the
TLS version, cipher suite and group. A request with no credentials gets the Basic challenge without counting toward
the lockout (browsers send credentials only after it); ten failed attempts from a source lock it out for the
session. The URL form puts the one-time password in the device's command line and possibly its history, as FTP on
the FortiOS CLI does; it stops working when the session ends, and the token is removed before any path is audited.
A connection that never completes its TLS handshake is audited as `tls-handshake-failed`. A successful HEAD records
nothing beyond the sign-in; a refused one is recorded. Requests that net/http rejects before the handler (malformed
request lines, oversized headers) get no record of their own. Every response carries `X-ZTG-Notice` with the
not-validated notice.

SCP and SFTP details. The host key fingerprint is shown in OpenSSH's form (`SHA256:` and base64), the certificate
fingerprint in colon hex. Sign-in and the handshake must finish within 60 seconds; a connection that fails before
sign-in is audited with the reason (for example the client offered none of the pinned algorithms). At most four
session channels per connection. Global requests, forwarding, pty, shell, agent and X11 requests are refused and
audited. OpenSSH 9 and later use SFTP for `scp` by default, so against SCP mode they need `scp -O`, or the technician
serves SFTP mode. In SCP mode an invalid scp command (for example `-r`) gets a protocol error line that explains the
refusal. Uploads keep the virtual path like FTP `STOR` (`scp -t fw/backup.cfg` stores `fw/backup.cfg`). SFTP listings
show nominal read-only permissions and no owner or group; reads may use any offset, and the SHA-256 is recorded when
one sequential pass covers the file; handles still open when a channel closes are audited as aborted and their
uploads discarded.

Security review (December 17, 2026), fixed before release:

- HTTPS: without Basic auth, a first path segment counts as a sign-in attempt only when it is shaped like a session
  password (20 characters from the credential alphabet). Browsers, wget and PowerShell request `/fw/image.bin`
  without credentials before the challenge, and those requests had counted toward the lockout. The failure table is
  capped at 4096 sources; past that, new sources share one count.
- FTPS: each control connection has its own TLS session ticket key, and a data connection must resume that session
  (as vsftpd's `require_ssl_reuse` does), so another host behind the same address that races for the passive port
  gets nothing. curl built on OpenSSL and the Go test client resume as required.

FTPS session reuse opt-out (owner decision, December 17, 2026). The PR's native Windows CI showed that curl on
Windows (8.21.0, Schannel) starts a new TLS session on every FTPS data connection, so the required reuse refuses it.
The requirement stays on by default. `AllowNoTLSReuse` (CLI `--allow-no-tls-reuse`, an FTPS-only checkbox in the app)
accepts a data connection that does not resume the session for that one session; the data connection must still come
from the control connection's address, as in FTP mode. The session record carries `tls_reuse: not-required` and each
such transfer `tls_resumed: no`; the CLI and the app say that data connections are checked by source address only.
Other modes refuse the option. The Windows CI test checks both behaviors with that curl: refused and audited by
default, served with the opt-out.
- SFTP: a channel holds at most two open uploads, each reserving the per-upload cap, and an upload with no WRITE for
  a minute is discarded. Refused STAT, LSTAT and REALPATH lookups are audited. A read closed before the end of the
  file is recorded as aborted with reason `partial-read`.

Dependency: SCP and SFTP use `golang.org/x/crypto/ssh` v0.58.0, the first cryptographic dependency outside the
standard library, justified in its commit (14 days public, same `x/sys` pin, no relevant advisory). SFTP is written
here rather than taken from a library, as FTP was, so that only the permitted operations exist.

Scope: SCP and SFTP are separate session choices on the same SSH engine, so a session offers exactly one
subsystem. Changing the TFTP warning: it now points to the encrypted modes ("serve with that encrypted mode
instead") rather than to other tools.
