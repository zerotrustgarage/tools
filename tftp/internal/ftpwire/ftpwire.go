// Package ftpwire parses FTP control-connection input and formats replies. Written from RFC 959,
// RFC 2428 (EPRT, EPSV), RFC 2577 (security considerations) and RFC 3659 (SIZE, MDTM). Every
// function here sees bytes from unauthenticated peers and has a fuzz target.
package ftpwire

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxLine bounds one control line, CR LF included. RFC 959 sets no limit; this leaves room for a
// four-letter verb and a path at the name policy's 1024-byte limit.
const MaxLine = 1100

var ErrSyntax = errors.New("syntax error")

type Command struct {
	Verb string
	Arg  string
}

// Parse reads one control line without its CR LF. The verb is three or four ASCII letters,
// matched without regard to case (RFC 959 section 5.3). The argument follows one space and may
// contain any printable UTF-8; control characters, including NUL and bare CR or LF, are refused.
func Parse(line []byte) (Command, error) {
	if len(line) == 0 || len(line) > MaxLine-2 || !utf8.Valid(line) {
		return Command{}, ErrSyntax
	}
	s := string(line)
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return Command{}, ErrSyntax
		}
	}
	verb, arg, hasArg := strings.Cut(s, " ")
	if len(verb) < 3 || len(verb) > 4 {
		return Command{}, ErrSyntax
	}
	for i := 0; i < len(verb); i++ {
		c := verb[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
			return Command{}, ErrSyntax
		}
	}
	if hasArg && arg == "" {
		return Command{}, ErrSyntax
	}
	return Command{Verb: strings.ToUpper(verb), Arg: arg}, nil
}

// ParsePORT decodes the RFC 959 "h1,h2,h3,h4,p1,p2" host-port argument (IPv4 only).
func ParsePORT(arg string) (netip.AddrPort, error) {
	parts := strings.Split(arg, ",")
	if len(parts) != 6 {
		return netip.AddrPort{}, ErrSyntax
	}
	var b [6]byte
	for i, p := range parts {
		if p == "" || len(p) > 3 {
			return netip.AddrPort{}, ErrSyntax
		}
		n, e := strconv.ParseUint(p, 10, 8)
		if e != nil {
			return netip.AddrPort{}, ErrSyntax
		}
		b[i] = byte(n)
	}
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{b[0], b[1], b[2], b[3]}), uint16(b[4])<<8|uint16(b[5])), nil
}

// ParseEPRT decodes the RFC 2428 "<d><proto><d><addr><d><port><d>" argument. The delimiter is
// any printable ASCII character other than a digit; protocol 1 is IPv4 and 2 is IPv6.
func ParseEPRT(arg string) (netip.AddrPort, error) {
	if len(arg) < 7 || arg[0] < 33 || arg[0] > 126 || arg[0] >= '0' && arg[0] <= '9' {
		return netip.AddrPort{}, ErrSyntax
	}
	parts := strings.Split(arg, string(arg[0]))
	if len(parts) != 5 || parts[0] != "" || parts[4] != "" {
		return netip.AddrPort{}, ErrSyntax
	}
	a, e := netip.ParseAddr(parts[2])
	if e != nil || a.Zone() != "" {
		return netip.AddrPort{}, ErrSyntax
	}
	switch parts[1] {
	case "1":
		if !a.Is4() {
			return netip.AddrPort{}, ErrSyntax
		}
	case "2":
		if !a.Is6() || a.Is4In6() {
			return netip.AddrPort{}, ErrSyntax
		}
	default:
		return netip.AddrPort{}, ErrSyntax
	}
	if parts[3] == "" || len(parts[3]) > 5 {
		return netip.AddrPort{}, ErrSyntax
	}
	p, e := strconv.ParseUint(parts[3], 10, 16)
	if e != nil || p == 0 {
		return netip.AddrPort{}, ErrSyntax
	}
	return netip.AddrPortFrom(a, uint16(p)), nil
}

// PASV formats the 227 reply for an IPv4 passive listener.
func PASV(a netip.AddrPort) (string, error) {
	ip := a.Addr().Unmap()
	if !ip.Is4() {
		return "", errors.New("PASV requires IPv4")
	}
	b := ip.As4()
	return fmt.Sprintf("227 Entering Passive Mode (%d,%d,%d,%d,%d,%d).", b[0], b[1], b[2], b[3], a.Port()>>8, a.Port()&0xff), nil
}

// EPSV formats the 229 reply (RFC 2428 section 3).
func EPSV(port uint16) string {
	return fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|).", port)
}

// Reply formats a single-line reply. Text is reduced to printable ASCII so that a file name echoed
// back can never inject a second reply line.
func Reply(code int, text string) string {
	return fmt.Sprintf("%03d %s\r\n", code, Printable(text))
}

// Printable replaces control characters and non-ASCII runes with '?'.
func Printable(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c < 0x20 || c >= 0x7f {
			b[i] = '?'
		}
	}
	return string(b)
}

// Quote formats a path for a 257 reply, doubling embedded quotes (RFC 959 appendix II).
func Quote(p string) string { return `"` + strings.ReplaceAll(p, `"`, `""`) + `"` }

// ListLine formats one entry in the conventional Unix "ls -l" layout that FTP clients parse.
// Names that contain a CR or LF are skipped by the caller; the name policy refuses them anyway.
func ListLine(name string, dir bool, size int64, mod, now time.Time) string {
	mode := "-r--r--r--"
	if dir {
		mode = "dr-xr-xr-x"
	}
	stamp := mod.UTC().Format("Jan _2 15:04")
	if now.Sub(mod) > 180*24*time.Hour || mod.After(now.Add(time.Hour)) {
		stamp = mod.UTC().Format("Jan _2  2006")
	}
	return fmt.Sprintf("%s 1 ztg ztg %13d %s %s\r\n", mode, size, stamp, name)
}

// MDTM formats a time-val (RFC 3659 section 2.3).
func MDTM(t time.Time) string { return t.UTC().Format("20060102150405") }
