package server

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// encodeSFTPRequest frames a client request, the inverse of readSFTPPacket and decodeSFTP. The
// integration tests use it as their SFTP client.
func encodeSFTPRequest(p sftpPacket) []byte {
	b := sftpOut{0, 0, 0, 0, p.Type}
	if p.Type == sftpInit {
		b = b.u32(p.Flags)
	} else {
		b = b.u32(p.ID)
		switch p.Type {
		case sftpOpen:
			b = b.str(p.Path).u32(p.Flags).attrs(p.Attrs)
		case sftpClose, sftpFstat, sftpReaddir, sftpRealpath, sftpStat, sftpLstat, sftpOpendir, sftpRemove, sftpRmdir, sftpReadlink:
			b = b.str(p.Path)
		case sftpRead:
			b = b.str(p.Path).u64(p.Offset).u32(p.Length)
		case sftpWrite:
			b = b.str(p.Path).u64(p.Offset).bytes(p.Data)
		case sftpSetstat, sftpFsetstat, sftpMkdir:
			b = b.str(p.Path).attrs(p.Attrs)
		case sftpRename, sftpSymlink:
			b = b.str(p.Path).str(p.Target)
		case sftpExtended:
			b = b.str(p.Target)
		}
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)-4))
	return b
}

// SFTPRequest exposes the encoder to the integration tests in package server_test.
type SFTPRequest = sftpPacket

func EncodeSFTPRequest(p SFTPRequest) []byte { return encodeSFTPRequest(p) }

func TestSFTPDecode(t *testing.T) {
	for _, p := range []sftpPacket{
		{Type: sftpOpen, ID: 7, Path: "/fw/image.bin", Flags: sftpFlagRead, Attrs: fileAttrs{Flags: sftpAttrPermissions | sftpAttrSize, Permissions: 0o644, Size: 9}},
		{Type: sftpRead, ID: 8, Path: "1", Offset: 1 << 40, Length: 32768},
		{Type: sftpWrite, ID: 9, Path: "2", Offset: 5, Data: []byte("data")},
		{Type: sftpRename, ID: 10, Path: "a", Target: "b"},
		{Type: sftpSetstat, ID: 11, Path: "a", Attrs: fileAttrs{Flags: sftpAttrUIDGID | sftpAttrACModTime, UID: 1, GID: 2, Atime: 3, Mtime: 4}},
		// Found by fuzzing: unknown flag bits plus the extended bit with no pairs.
		{Type: sftpOpen, ID: 12, Path: "0", Flags: 1, Attrs: fileAttrs{Flags: 0xfe303030}},
	} {
		got, e := decodeSFTP(encodeSFTPRequest(p)[4:])
		if e != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("%+v decoded as %+v, %v", p, got, e)
		}
	}
	// Extended attribute pairs are skipped; a count larger than the packet fails cleanly.
	b := sftpOut{sftpSetstat}.u32(1).str("p").u32(sftpAttrExtended).u32(1).str("k").str("v")
	if p, e := decodeSFTP(b); e != nil || p.Path != "p" {
		t.Fatal(p, e)
	}
	b = sftpOut{sftpSetstat}.u32(1).str("p").u32(sftpAttrExtended).u32(1 << 31)
	if _, e := decodeSFTP(b); e == nil {
		t.Fatal("huge extended count accepted")
	}
	for _, bad := range [][]byte{nil, {sftpInit}, {sftpOpen, 0, 0, 0}, sftpOut{sftpStat}.u32(1).u32(10), sftpOut{sftpClose}.u32(1).str("h").u32(0)} {
		if _, e := decodeSFTP(bad); e == nil {
			t.Fatalf("%x accepted", bad)
		}
	}
	if p, e := decodeSFTP(sftpOut{99}.u32(5)); e != nil || p.Type != 99 || p.ID != 5 {
		t.Fatal("unknown type must decode for an OP_UNSUPPORTED answer")
	}
	buf := make([]byte, sftpMaxPacket)
	if _, e := readSFTPPacket(bytes.NewReader([]byte{0, 0x10, 0, 0}), buf); e != errSFTPTooLarge {
		t.Fatal("oversized packet accepted", e)
	}
}

// FuzzSFTPDecode covers the framing and packet decoder that every byte from an SFTP client reaches.
func FuzzSFTPDecode(f *testing.F) {
	f.Add(encodeSFTPRequest(sftpPacket{Type: sftpInit, Flags: 3}))
	f.Add(encodeSFTPRequest(sftpPacket{Type: sftpOpen, ID: 1, Path: "fw/image.bin", Flags: sftpFlagWrite | sftpFlagCreat | sftpFlagTrunc, Attrs: fileAttrs{Flags: sftpAttrPermissions, Permissions: 0o644}}))
	f.Add(encodeSFTPRequest(sftpPacket{Type: sftpWrite, ID: 2, Path: "1", Data: []byte("abc")}))
	f.Add(encodeSFTPRequest(sftpPacket{Type: sftpRead, ID: 3, Path: "1", Length: 1 << 20}))
	f.Add(encodeSFTPRequest(sftpPacket{Type: sftpExtended, ID: 4, Target: "limits@openssh.com"}))
	f.Add([]byte(sftpOut{0, 0, 0, 13, sftpSetstat}.u32(1).str("p").u32(sftpAttrExtended).u32(1 << 30)))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 1})
	f.Fuzz(func(t *testing.T, in []byte) {
		buf := make([]byte, sftpMaxPacket)
		r := bytes.NewReader(in)
		for {
			b, e := readSFTPPacket(r, buf)
			if e != nil {
				return
			}
			if len(b) == 0 || len(b) > sftpMaxPacket {
				t.Fatalf("frame of %d bytes", len(b))
			}
			p, e := decodeSFTP(b)
			// INIT and EXTENDED ignore trailing data and unknown types keep only their ID, so only
			// the fully decoded requests (types 3 to 20) must round-trip.
			if e != nil || p.Type < sftpOpen || p.Type > sftpSymlink {
				continue
			}
			// A decoded request re-encodes to a packet that decodes the same way.
			again, e := decodeSFTP(encodeSFTPRequest(p)[4:])
			if e != nil || !reflect.DeepEqual(again, p) {
				t.Fatalf("%+v re-decoded as %+v, %v", p, again, e)
			}
		}
	})
}

func TestSCPCommand(t *testing.T) {
	for line, want := range map[string]scpCommand{
		"scp -f fw/image.bin":                 {Path: "fw/image.bin"},
		"scp -v -p -f -- -odd":                {Verbose: true, Preserve: true, Path: "-odd"},
		"scp -d -t /backups/":                 {Sink: true, Dir: true, Path: "/backups/"},
		`scp -t 'a b/c'"d e"\ f`:              {Sink: true, Path: "a b/cd e f"},
		`scp -pt "it\"s \$x"`:                 {Sink: true, Preserve: true, Path: `it"s $x`},
		"scp -t ''":                           {Sink: true, Path: "."},
		"scp\t-f\tx":                          {Path: "x"},
		`scp -f 'semi;colon|and&star*'`:       {Path: "semi;colon|and&star*"},
		`scp -f back\\slash`:                  {Path: `back\slash`},
		"scp -f \xc3\xa9t\xc3\xa9.bin":        {Path: "été.bin"},
		`scp -f "with 'single' inside"`:       {Path: "with 'single' inside"},
		`scp -f 'with "double" inside'`:       {Path: `with "double" inside`},
		`scp -f "back\slash kept"`:            {Path: `back\slash kept`},
		`scp -t -- --`:                        {Sink: true, Path: "--"},
		"scp -f a\\ b":                        {Path: "a b"},
		"scp -f    spaced   ":                 {Path: "spaced"},
		`scp -f "#not-a-comment" `:            {Path: "#not-a-comment"},
		`scp -f \~home`:                       {Path: "~home"},
		"scp -f x=y":                          {Path: "x=y"},
		"scp -f percent%":                     {Path: "percent%"},
		"scp -f 'tab\tinside'":                {},
		"scp -f a;reboot":                     {},
		"scp -f $(reboot)":                    {},
		"scp -f `reboot`":                     {},
		`scp -f "$HOME"`:                      {},
		"scp -f *.bin":                        {},
		"scp -f ~/x":                          {},
		"scp -f a > b":                        {},
		"scp -r -f fw":                        {},
		"scp -rf fw":                          {},
		"scp -f -S x fw":                      {},
		"scp -t -f x":                         {},
		"scp x":                               {},
		"scp -f a b":                          {},
		"scp -f":                              {},
		"sh -c 'scp -f x'":                    {},
		"/usr/bin/scp -f x":                   {},
		"scp -f 'unterminated":                {},
		`scp -f "unterminated`:                {},
		`scp -f dangling\`:                    {},
		"scp -f a\nreboot":                    {},
		"scp -f a\x00":                        {},
		"scp -f " + strings.Repeat("a", 5000): {},
	} {
		got, e := parseSCPCommand(line)
		if want.Path == "" {
			if e == nil {
				t.Errorf("%q accepted as %+v", line, got)
			}
			continue
		}
		if e != nil || got != want {
			t.Errorf("%q: %+v, %v; want %+v", line, got, e, want)
		}
	}
	if _, e := parseSCPCommand("scp -r -t x"); e != errSCPRecursive {
		t.Fatal("recursion must be refused with its own explanation", e)
	}
}

// FuzzSCPCommand covers the exec command parser, reachable by any signed-in SCP client.
func FuzzSCPCommand(f *testing.F) {
	for _, s := range []string{"scp -f fw/image.bin", "scp -v -p -t -- '/a b/'", `scp -t "x\"y"`, `scp -f a\ b`, "scp -r -f x", "scp -f $(id)", "scp -pt ''"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, line string) {
		c, e := parseSCPCommand(line)
		if e != nil {
			return
		}
		if c.Path == "" {
			t.Fatal("empty path accepted")
		}
		// Quoting the parsed path for a shell must give back the same command.
		flag := "-f"
		if c.Sink {
			flag = "-t"
		}
		quoted := "'" + strings.ReplaceAll(c.Path, "'", `'\''`) + "'"
		again, e := parseSCPCommand("scp " + flag + " -- " + quoted)
		if e != nil || again.Path != c.Path || again.Sink != c.Sink {
			t.Fatalf("%q: %+v then %+v, %v", line, c, again, e)
		}
	})
}

func TestSCPControl(t *testing.T) {
	for line, want := range map[string]scpControl{
		"C0644 12 image.bin":              {Kind: 'C', Mode: 0o644, Size: 12, Name: "image.bin"},
		"C755 0 a b":                      {Kind: 'C', Mode: 0o755, Name: "a b"},
		"D0755 0 dir":                     {Kind: 'D', Mode: 0o755, Name: "dir"},
		"E":                               {Kind: 'E'},
		"T1700000000 0 1700000001 999999": {Kind: 'T', Mtime: 1700000000, Atime: 1700000001},
		"\x01scp: warning":                {Kind: 1, Text: "scp: warning"},
		"\x02scp: fatal":                  {Kind: 2, Text: "scp: fatal"},
	} {
		got, e := parseSCPControl([]byte(line))
		if e != nil || got != want {
			t.Errorf("%q: %+v, %v", line, got, e)
		}
	}
	for _, bad := range []string{"", "C0644 12", "C0844 1 x", "C06440 1 x", "C0644 -1 x", "C0644 1x x", "C0644 1 ../x", "C0644 1 ..", "C0644 1 .", "C0644 1 a/b", "C0644 99999999999999999999 x", "C 1 x", "E1", "T1 0 1", "T1 1000000 1 0", "X", "C0644 1 "} {
		if c, e := parseSCPControl([]byte(bad)); e == nil {
			t.Errorf("%q accepted as %+v", bad, c)
		}
	}
	if _, e := parseSCPControl([]byte("C0644 1 " + strings.Repeat("a", scpMaxLine))); e == nil {
		t.Error("overlong line accepted")
	}
}

// FuzzSCPControl covers the control line parser, reachable by any SCP client uploading.
func FuzzSCPControl(f *testing.F) {
	for _, s := range []string{"C0644 12 image.bin", "D0755 0 d", "E", "T1 0 2 0", "\x01warn", "C0644 1 ../x", "C7777 999999999999999999 n"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		c, e := parseSCPControl(line)
		if e != nil || c.Kind != 'C' {
			return
		}
		if c.Size < 0 || c.Mode > 0o7777 || c.Name == "" || c.Name == "." || c.Name == ".." || strings.ContainsAny(c.Name, "/\x00\n") {
			t.Fatalf("%q accepted as %+v", line, c)
		}
		again, e := parseSCPControl([]byte(fmt.Sprintf("C%04o %d %s", c.Mode, c.Size, c.Name)))
		if e != nil || again != c {
			t.Fatalf("%q: %+v then %+v, %v", line, c, again, e)
		}
	})
}

func TestVirtualPath(t *testing.T) {
	for in, want := range map[string]string{"": "", "/": "", ".": "", "/fw/./image.bin": "fw/image.bin", "fw/../top.cfg": "top.cfg", `fw\image.bin`: "fw/image.bin"} {
		if got, e := virtualPath(in); e != nil || got != want {
			t.Errorf("%q: %q %v", in, got, e)
		}
	}
	for _, bad := range []string{"..", "/../x", "fw/../../x", "CON", "a:b"} {
		if _, e := virtualPath(bad); e == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
