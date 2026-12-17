package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
	"github.com/zerotrustgarage/tools/tftp/internal/server"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

func ftpConfig(t *testing.T, upload bool) server.Config {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "images")
	os.MkdirAll(filepath.Join(root, "fw"), 0700)
	os.WriteFile(filepath.Join(root, "fw", "image.bin"), bytes.Repeat([]byte("FGT\x00\xff\r\n"), 3000), 0600)
	os.WriteFile(filepath.Join(root, "top.cfg"), []byte("hostname a\n"), 0600)
	os.WriteFile(filepath.Join(base, "secret"), []byte("outside"), 0600)
	user, pass := server.Credentials()
	c := server.Config{Root: root, Protocol: server.FTP, User: user, Password: pass, AcceptCleartext: true, AcceptedBy: "tech"}
	if upload {
		c.Upload, c.UploadMax, c.FreeFloor = filepath.Join(base, "collected"), 4096, 1
	}
	return c
}

type ftpClient struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
}

func dialFTP(t *testing.T, addr string) *ftpClient {
	t.Helper()
	c, e := net.DialTimeout("tcp", addr, 5*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(20 * time.Second))
	f := &ftpClient{t: t, conn: c, r: bufio.NewReader(c)}
	if code, text := f.read(); code != 220 || !strings.Contains(text, "Cleartext") {
		t.Fatalf("banner %d %s", code, text)
	}
	return f
}

// read returns the final line of a reply, skipping multi-line continuation.
func (f *ftpClient) read() (int, string) {
	f.t.Helper()
	for {
		line, e := f.r.ReadString('\n')
		if e != nil {
			f.t.Fatalf("read reply: %v", e)
		}
		line = strings.TrimRight(line, "\r\n")
		if len(line) >= 4 && line[3] == ' ' {
			code, _ := strconv.Atoi(line[:3])
			return code, line[4:]
		}
	}
}
func (f *ftpClient) cmd(want int, format string, args ...any) string {
	f.t.Helper()
	fmt.Fprintf(f.conn, format+"\r\n", args...)
	code, text := f.read()
	if code != want {
		f.t.Fatalf("%s: got %d %s, want %d", fmt.Sprintf(format, args...), code, text, want)
	}
	return text
}
func (f *ftpClient) login(c server.Config) {
	f.t.Helper()
	f.cmd(331, "USER %s", c.User)
	f.cmd(230, "PASS %s", c.Password)
}

// epsv opens a passive data connection and returns it with the 150 reply already read.
func (f *ftpClient) transfer(addr, cmd string, want int) net.Conn {
	f.t.Helper()
	text := f.cmd(229, "EPSV")
	port := strings.TrimSuffix(strings.Split(text, "|||")[1], "|).")
	host, _, _ := net.SplitHostPort(addr)
	d, e := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
	if e != nil {
		f.t.Fatal(e)
	}
	fmt.Fprintf(f.conn, "%s\r\n", cmd)
	if code, text := f.read(); code != want {
		f.t.Fatalf("%s: %d %s", cmd, code, text)
	}
	return d
}

func TestFTPStartRequirements(t *testing.T) {
	for name, edit := range map[string]func(*server.Config){
		"risk not accepted": func(c *server.Config) { c.AcceptCleartext = false },
		"no credentials":    func(c *server.Config) { c.Password = "" },
		"single port":       func(c *server.Config) { c.SinglePort = true },
		"bad passive range": func(c *server.Config) { c.PassiveMin, c.PassiveMax = 80, 90 },
		"bad protocol":      func(c *server.Config) { c.Protocol = "gopher" },
	} {
		c := ftpConfig(t, false)
		c.Audit, c.Bind, c.Duration = io.Discard, "127.0.0.1", time.Minute
		edit(&c)
		if s, e := server.Start(context.Background(), c); e == nil {
			s.Stop()
			t.Errorf("%s: started", name)
		}
	}
	c := ftpConfig(t, false)
	c.Audit, c.Bind = io.Discard, "127.0.0.1"
	if s, e := server.StartService(context.Background(), c); e == nil {
		s.Stop()
		t.Error("FTP started as a service")
	}
	u1, p1 := server.Credentials()
	u2, p2 := server.Credentials()
	if u1 == u2 || p1 == p2 || len(p1) != 20 || strings.ContainsAny(p1, "0O1lI") || !strings.HasPrefix(u1, "ztg-") {
		t.Fatalf("credentials %s %s / %s %s", u1, p1, u2, p2)
	}
}

func TestFTPSession(t *testing.T) {
	defer server.SetFTPFailureDelay(time.Millisecond)()
	for _, bind := range []string{"127.0.0.1", "::1"} {
		t.Run(bind, func(t *testing.T) {
			c := ftpConfig(t, true)
			c.Bind = bind
			s, log := start(t, c)
			addr := s.Addresses()[0]
			f := dialFTP(t, addr)
			f.cmd(530, "LIST")
			f.cmd(503, "PASS x")
			f.cmd(331, "USER %s", c.User)
			f.cmd(530, "PASS wrong-password")
			f.cmd(502, "AUTH TLS")
			f.login(c)
			f.cmd(257, "PWD")
			f.cmd(250, "CWD fw")
			if text := f.cmd(257, "PWD"); !strings.HasPrefix(text, `"/fw"`) {
				t.Fatal(text)
			}
			f.cmd(250, "CDUP")
			f.cmd(550, "CWD ..")
			f.cmd(550, "CWD top.cfg")
			f.cmd(200, "TYPE I")
			want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
			if text := f.cmd(213, "SIZE fw/image.bin"); text != fmt.Sprint(len(want)) {
				t.Fatal(text)
			}
			f.cmd(550, "SIZE fw")

			// Download in passive mode; bytes must be identical, CR LF included.
			d := f.transfer(addr, "RETR /fw/image.bin", 150)
			got, _ := io.ReadAll(d)
			d.Close()
			f.read()
			if !bytes.Equal(got, want) {
				t.Fatalf("RETR returned %d bytes, want %d", len(got), len(want))
			}
			// ASCII type still sends files unchanged.
			f.cmd(200, "TYPE A")
			d = f.transfer(addr, "RETR fw/image.bin", 150)
			got, _ = io.ReadAll(d)
			d.Close()
			f.read()
			if !bytes.Equal(got, want) {
				t.Fatal("TYPE A changed the file")
			}
			f.cmd(200, "TYPE I")

			// Listing hides everything outside the root.
			d = f.transfer(addr, "LIST -la", 150)
			listing, _ := io.ReadAll(d)
			d.Close()
			f.read()
			if !strings.Contains(string(listing), " fw\r\n") || !strings.Contains(string(listing), " top.cfg\r\n") || strings.Contains(string(listing), "secret") {
				t.Fatalf("listing %q", listing)
			}
			d = f.transfer(addr, "NLST fw", 150)
			listing, _ = io.ReadAll(d)
			d.Close()
			f.read()
			if string(listing) != "image.bin\r\n" {
				t.Fatalf("NLST %q", listing)
			}

			// Refusals: outside the root, missing files and every change command.
			for _, bad := range []string{"../secret", "/../secret", "fw/../../secret", "CON", "missing.bin"} {
				f.cmd(229, "EPSV")
				f.cmd(550, "RETR %s", bad)
			}
			for _, change := range []string{"DELE top.cfg", "RMD fw", "MKD x", "RNFR top.cfg", "APPE top.cfg", "SITE CHMOD 777 top.cfg", "STOU"} {
				f.cmd(550, "%s", change)
			}

			// Upload: lands in the private drop box, never in the served root.
			payload := []byte("hostname fgt\nset admin-telnet enable\n")
			d = f.transfer(addr, "STOR fw/backup.cfg", 150)
			d.Write(payload)
			d.Close()
			if code, text := f.read(); code != 226 {
				t.Fatalf("STOR %d %s", code, text)
			}
			if _, e := os.Stat(filepath.Join(c.Root, "fw", "backup.cfg")); !os.IsNotExist(e) {
				t.Fatal("upload reached the served root")
			}
			receipts, e := store.List(c.Upload, 10)
			if e != nil || len(receipts) != 1 || receipts[0].Name != "fw/backup.cfg" || receipts[0].Bytes != int64(len(payload)) {
				t.Fatal(receipts, e)
			}
			// Over the size cap: refused and nothing committed. The refusals above used up this
			// second's per-source audit allowance (ten lines), so start a fresh second.
			time.Sleep(1100 * time.Millisecond)
			d = f.transfer(addr, "STOR big.bin", 150)
			d.Write(make([]byte, 5000))
			d.Close()
			f.read()
			if receipts, _ = store.List(c.Upload, 10); len(receipts) != 1 {
				t.Fatal("oversized upload was committed")
			}
			f.cmd(221, "QUIT")

			recs := records(t, s, log)
			if recs[0].Op != "session" || recs[0].Reason != "cleartext-risk-accepted" || recs[0].Options["accepted_by"] != "tech" {
				t.Fatalf("first record %+v", recs[0])
			}
			seen := map[string]bool{}
			for _, r := range recs {
				if r.Protocol != audit.FTP {
					t.Fatalf("protocol label %q", r.Protocol)
				}
				seen[r.Op+"/"+r.Result+"/"+r.Reason] = true
				if r.Op == "read" && r.Result == "complete" {
					sum := sha256.Sum256(want)
					if r.SHA256 != hex.EncodeToString(sum[:]) || r.Bytes != int64(len(want)) {
						t.Fatalf("read record %+v", r)
					}
				}
			}
			for _, k := range []string{"login/complete/", "login/refused/bad-credentials", "read/complete/", "list/complete/", "write/complete/", "write/refused/too-large", "read/refused/name-policy", "read/refused/not-found", "command/refused/not-permitted"} {
				if !seen[k] {
					t.Errorf("no %s record", k)
				}
			}
			if bytes.Contains(log.Bytes(), []byte(c.Password)) || bytes.Contains(log.Bytes(), []byte("wrong-password")) {
				t.Fatal("a password reached the audit log")
			}
		})
	}
}

func TestFTPReadOnlyAndLockout(t *testing.T) {
	defer server.SetFTPFailureDelay(time.Millisecond)()
	c := ftpConfig(t, false)
	s, log := start(t, c)
	addr := s.Addresses()[0]
	f := dialFTP(t, addr)
	f.login(c)
	f.transfer(addr, "STOR x.cfg", 550).Close()

	g := dialFTP(t, addr)
	for i := 0; i < 2; i++ {
		g.cmd(331, "USER %s", c.User)
		g.cmd(530, "PASS nope")
	}
	g.cmd(331, "USER %s", c.User)
	g.cmd(421, "PASS nope")
	if _, e := g.r.ReadByte(); e == nil {
		t.Fatal("connection stayed open after three failures")
	}
	recs := records(t, s, log)
	failed := 0
	for _, r := range recs {
		if r.Op == "write" && r.Reason != "write-disabled" {
			t.Fatalf("write record %+v", r)
		}
		if r.Reason == "bad-credentials" {
			failed++
		}
	}
	if failed != 3 {
		t.Fatalf("%d failed-login records", failed)
	}
}

func TestFTPActiveModeIsRestricted(t *testing.T) {
	c := ftpConfig(t, false)
	s, _ := start(t, c)
	addr := s.Addresses()[0]
	f := dialFTP(t, addr)
	f.login(c)
	f.cmd(504, "PORT 192,0,2,1,195,80")
	f.cmd(504, "PORT 127,0,0,1,0,80")
	f.cmd(504, "EPRT |1|192.0.2.1|50000|")
	f.cmd(501, "EPRT |1|127.0.0.1|0|")

	// A valid active transfer back to the client's own address.
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	f.cmd(200, "EPRT |1|127.0.0.1|%d|", port)
	fmt.Fprintf(f.conn, "RETR top.cfg\r\n")
	d, e := ln.Accept()
	if e != nil {
		t.Fatal(e)
	}
	got, _ := io.ReadAll(d)
	d.Close()
	if code, _ := f.read(); code != 150 || string(got) != "hostname a\n" {
		t.Fatalf("active RETR %d %q", code, got)
	}
	if code, _ := f.read(); code != 226 {
		t.Fatal(code)
	}
	f.cmd(200, "EPSV ALL")
	f.cmd(501, "PORT 127,0,0,1,195,80")
}

func TestFTPAllowlistAndSessionEnd(t *testing.T) {
	c := ftpConfig(t, false)
	c.Allow = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	s, log := start(t, c)
	conn, e := net.Dial("tcp", s.Addresses()[0])
	if e != nil {
		t.Fatal(e)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if n, _ := conn.Read(make([]byte, 64)); n != 0 {
		t.Fatal("refused source received a banner")
	}
	conn.Close()
	recs := records(t, s, log)
	if r := recs[len(recs)-1]; r.Op != "connect" || r.Reason != "outside-allowlist" {
		t.Fatalf("%+v", r)
	}

	// Stopping the session closes logged-in control connections with 421.
	c = ftpConfig(t, false)
	s, _ = start(t, c)
	f := dialFTP(t, s.Addresses()[0])
	f.login(c)
	s.Stop()
	if code, _ := f.read(); code != 421 {
		t.Fatalf("session end sent %d", code)
	}
}

func TestFTPCurlInterop(t *testing.T) {
	curl, e := exec.LookPath("curl")
	if e != nil {
		t.Skip("curl not installed")
	}
	c := ftpConfig(t, true)
	c.UploadMax = 1 << 20
	s, _ := start(t, c)
	addr := s.Addresses()[0]
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
	base := []string{"--noproxy", "*", "--silent", "--show-error", "--max-time", "20", "--user", c.User + ":" + c.Password}
	for name, mode := range map[string][]string{"epsv": nil, "pasv": {"--disable-epsv"}, "active": {"--ftp-port", "-"}} {
		args := append(append(append([]string{}, base...), mode...), "ftp://"+addr+"/fw/image.bin")
		out, e := exec.Command(curl, args...).Output()
		if e != nil || !bytes.Equal(out, want) {
			t.Fatalf("%s download: %v (%d bytes)", name, e, len(out))
		}
	}
	up := filepath.Join(t.TempDir(), "running.cfg")
	os.WriteFile(up, []byte("config system global\nend\n"), 0600)
	if out, e := exec.Command(curl, append(base, "-T", up, "ftp://"+addr+"/")...).CombinedOutput(); e != nil {
		t.Fatalf("upload: %v %s", e, out)
	}
	if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 || receipts[0].Name != "running.cfg" {
		t.Fatal(receipts, e)
	}
	bad := append([]string{}, base...)
	bad[len(bad)-1] = c.User + ":wrong"
	if e := exec.Command(curl, append(bad, "ftp://"+addr+"/top.cfg")...).Run(); e == nil {
		t.Fatal("curl logged in with a wrong password")
	}
	if !strings.Contains(ftpwire.Reply(220, server.FTPBanner), "CUI") {
		t.Fatal("banner must warn about CUI")
	}
}
