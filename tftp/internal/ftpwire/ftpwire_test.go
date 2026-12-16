package ftpwire

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	good := map[string]Command{
		"USER ztg":         {"USER", "ztg"},
		"retr dir/a b.bin": {"RETR", "dir/a b.bin"},
		"PWD":              {"PWD", ""},
		"Pasv":             {"PASV", ""},
		"CWD /":            {"CWD", "/"},
	}
	for in, want := range good {
		got, e := Parse([]byte(in))
		if e != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, e, want)
		}
	}
	for _, in := range []string{"", "US", "USERS x", "US3R x", "USER ", "RETR a\x00b", "RETR a\rb", "RETR a\nb", "RETR \xff", "RETR a\x7f", strings.Repeat("A", MaxLine)} {
		if _, e := Parse([]byte(in)); e == nil {
			t.Errorf("Parse(%q) accepted", in)
		}
	}
}

func TestPORT(t *testing.T) {
	a, e := ParsePORT("192,168,1,20,195,80")
	if e != nil || a != netip.MustParseAddrPort("192.168.1.20:50000") {
		t.Fatal(a, e)
	}
	for _, in := range []string{"", "1,2,3,4,5", "1,2,3,4,5,6,7", "256,1,1,1,1,1", "1,2,3,4,5,-1", "1,2,3,4,5,0x1", "1,,3,4,5,6", " 1,2,3,4,5,6"} {
		if _, e := ParsePORT(in); e == nil {
			t.Errorf("ParsePORT(%q) accepted", in)
		}
	}
	r, e := PASV(netip.MustParseAddrPort("10.0.0.5:50000"))
	if e != nil || r != "227 Entering Passive Mode (10,0,0,5,195,80)." {
		t.Fatal(r, e)
	}
	if _, e := PASV(netip.MustParseAddrPort("[fe80::1]:1")); e == nil {
		t.Fatal("PASV accepted IPv6")
	}
}

func TestEPRT(t *testing.T) {
	for in, want := range map[string]string{
		"|1|192.168.1.20|50000|": "192.168.1.20:50000",
		"|2|fd00::5|1025|":       "[fd00::5]:1025",
		"!1!10.0.0.1!2000!":      "10.0.0.1:2000",
	} {
		got, e := ParseEPRT(in)
		if e != nil || got != netip.MustParseAddrPort(want) {
			t.Errorf("ParseEPRT(%q) = %v, %v", in, got, e)
		}
	}
	for _, in := range []string{"", "|1|10.0.0.1|0|", "|2|10.0.0.1|21|", "|1|fd00::1|21|", "|3|10.0.0.1|21|", "1110.0.0.1121", "|1|10.0.0.1|21", "|1|10.0.0.1|65536|", "|2|fe80::1%eth0|21|", "|2|::ffff:10.0.0.1|21|", " 1 10.0.0.1 21 "} {
		if _, e := ParseEPRT(in); e == nil {
			t.Errorf("ParseEPRT(%q) accepted", in)
		}
	}
	if EPSV(50000) != "229 Entering Extended Passive Mode (|||50000|)." {
		t.Fatal(EPSV(50000))
	}
}

func TestReplyIsOneLine(t *testing.T) {
	r := Reply(550, "bad\r\n230 Logged in é")
	if strings.Count(r, "\r\n") != 1 || !strings.HasPrefix(r, "550 bad??230 Logged in ??") {
		t.Fatalf("%q", r)
	}
	if Quote(`a"b`) != `"a""b"` {
		t.Fatal(Quote(`a"b`))
	}
}

func TestListLine(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	got := ListLine("FGT_100F-v7.6.bin", false, 123, now.Add(-time.Hour), now)
	if got != "-r--r--r-- 1 ztg ztg           123 Dec 15 11:00 FGT_100F-v7.6.bin\r\n" {
		t.Fatalf("%q", got)
	}
	if got := ListLine("old", true, 0, now.AddDate(-1, 0, 0), now); !strings.Contains(got, "Dec 15  2025") || got[0] != 'd' {
		t.Fatalf("%q", got)
	}
	if MDTM(now) != "20261215120000" {
		t.Fatal(MDTM(now))
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"USER ztg", "PASS x", "RETR a/b.bin", "EPRT |1|1.2.3.4|5|", "PORT 1,2,3,4,5,6", "\x00", "RETR \xff"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		c, e := Parse(b)
		if e != nil {
			return
		}
		if len(c.Verb) < 3 || len(c.Verb) > 4 || strings.ToUpper(c.Verb) != c.Verb || strings.ContainsAny(c.Arg, "\r\n\x00") {
			t.Fatalf("Parse(%q) = %+v", b, c)
		}
		if !strings.HasPrefix(Reply(500, c.Arg), "500 ") || strings.Count(Reply(500, c.Arg), "\r\n") != 1 {
			t.Fatal("reply injection")
		}
	})
}

func FuzzAddress(f *testing.F) {
	for _, s := range []string{"192,168,1,20,195,80", "|1|192.168.1.20|50000|", "|2|fd00::5|1025|", ",,,,,", "|||||"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if a, e := ParsePORT(s); e == nil && !a.Addr().Is4() {
			t.Fatalf("PORT %q gave %v", s, a)
		}
		if a, e := ParseEPRT(s); e == nil && (a.Port() == 0 || a.Addr().Zone() != "" || a.Addr().Is4In6()) {
			t.Fatalf("EPRT %q gave %v", s, a)
		}
	})
}
