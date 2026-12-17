package server_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/server"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

func ftpsConfig(t *testing.T, upload bool) server.Config {
	t.Helper()
	c := ftpConfig(t, upload)
	c.Protocol, c.AcceptCleartext = server.FTPS, false
	return c
}

// pinned trusts exactly the session's certificate, as a technician does by comparing fingerprints.
func pinned(s *server.Server, cache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		// A fixed name keys the session cache, so data connections on other ports resume the control
		// connection's session, as FTPS clients do and the server requires.
		ServerName:         "ztg-tftp-session",
		InsecureSkipVerify: true,
		ClientSessionCache: cache,
		VerifyConnection: func(cs tls.ConnectionState) error {
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if server.ColonHex(sum[:]) != s.Fingerprint() {
				return errors.New("fingerprint mismatch")
			}
			return nil
		},
	}
}

// dialFTPS connects, checks the banner and upgrades the control connection with AUTH TLS.
func dialFTPS(t *testing.T, s *server.Server, cfg *tls.Config) *ftpClient {
	t.Helper()
	c, e := net.DialTimeout("tcp", s.Addresses()[0], 5*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(20 * time.Second))
	f := &ftpClient{t: t, conn: c, r: bufio.NewReader(c)}
	if code, text := f.read(); code != 220 || !strings.Contains(text, "FTPS") || !strings.Contains(text, "CMMC") {
		t.Fatalf("banner %d %s", code, text)
	}
	f.cmd(234, "AUTH TLS")
	tc := tls.Client(c, cfg)
	if e := tc.Handshake(); e != nil {
		t.Fatal(e)
	}
	f.conn, f.r = tc, bufio.NewReader(tc)
	return f
}

// tlsTransfer opens a passive data connection, sends cmd, reads the 150 and starts TLS on the data
// connection the way FTPS clients do.
func (f *ftpClient) tlsTransfer(addr, cmd string, cfg *tls.Config) *tls.Conn {
	f.t.Helper()
	d := f.transfer(addr, cmd, 150)
	tc := tls.Client(d, cfg)
	if e := tc.Handshake(); e != nil {
		f.t.Fatal(e)
	}
	return tc
}

func TestFTPSSession(t *testing.T) {
	defer server.SetFTPFailureDelay(time.Millisecond)()
	c := ftpsConfig(t, true)
	s, log := start(t, c)
	addr := s.Addresses()[0]
	if s.Fingerprint() == "" || s.Label() == "" || !strings.Contains(s.Label(), "not FedRAMP authorized or CMMC validated") {
		t.Fatalf("fingerprint %q label %q", s.Fingerprint(), s.Label())
	}

	// Before TLS: no sign-in, no PBSZ or PROT, only AUTH TLS.
	plain := dialFTP2(t, addr)
	plain.cmd(530, "USER %s", c.User)
	plain.cmd(503, "PBSZ 0")
	plain.cmd(503, "PROT P")
	plain.cmd(504, "AUTH SSL")

	cfg := pinned(s, tls.NewLRUClientSessionCache(4))
	f := dialFTPS(t, s, cfg)
	f.cmd(503, "AUTH TLS")
	f.cmd(331, "USER %s", c.User)
	f.cmd(530, "PASS wrong-password")
	f.login(c)
	f.cmd(503, "PROT P")
	f.cmd(200, "PBSZ 0")
	f.cmd(536, "PROT C")
	f.cmd(504, "PROT S")
	f.cmd(521, "NLST")
	f.cmd(200, "PROT P")
	f.cmd(534, "CCC")

	d := f.tlsTransfer(addr, "RETR fw/image.bin", cfg)
	got, e := io.ReadAll(d)
	if e != nil {
		t.Fatal(e)
	}
	f.read()
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
	if !bytes.Equal(got, want) {
		t.Fatalf("download %d bytes, want %d", len(got), len(want))
	}

	d = f.tlsTransfer(addr, "NLST", cfg)
	list, _ := io.ReadAll(d)
	f.read()
	if !strings.Contains(string(list), "top.cfg") {
		t.Fatalf("listing %q", list)
	}

	d = f.tlsTransfer(addr, "STOR running.cfg", cfg)
	io.WriteString(d, "config system global\nend\n")
	d.Close()
	if code, text := f.read(); code != 226 {
		t.Fatalf("upload %d %s", code, text)
	}
	if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 || receipts[0].Name != "running.cfg" {
		t.Fatal(receipts, e)
	}

	// A plain data connection after PROT P fails the handshake and the transfer is refused.
	raw := f.transfer(addr, "RETR top.cfg", 150)
	raw.Write([]byte("not a TLS client hello\r\n"))
	raw.Close()
	if code, _ := f.read(); code != 425 {
		t.Fatalf("plain data connection accepted: %d", code)
	}
	// A TLS data connection that does not resume this control connection's session, such as another
	// host behind the same address racing for the passive port, is refused.
	raced := f.transfer(addr, "RETR top.cfg", 150)
	other := pinned(s, nil)
	other.ServerName = "someone-else"
	if tc := tls.Client(raced, other); tc.Handshake() == nil {
		if b, _ := io.ReadAll(tc); len(b) > 0 {
			t.Fatal("a data connection without session reuse received the file")
		}
	}
	if code, _ := f.read(); code != 425 {
		t.Fatalf("data connection without session reuse accepted: %d", code)
	}
	f.cmd(221, "QUIT")

	s.Stop()
	s.Wait()
	text := log.String()
	for _, want := range []string{`"reason":"encrypted-session"`, `"fingerprint":"` + s.Fingerprint(), `"fips140_module"`, `"reason":"bad-credentials"`, `"reason":"data-unprotected"`, `"op":"write"`, `"reason":"tls-handshake-failed"`, `"reason":"tls-session-not-resumed"`, "FTPS: encrypted"} {
		if !strings.Contains(text, want) {
			t.Errorf("audit lacks %s", want)
		}
	}
	if strings.Contains(text, c.Password) || strings.Contains(text, "cleartext-risk-accepted") {
		t.Error("audit holds the password or a cleartext acceptance")
	}
}

// dialFTP2 is dialFTP for a banner that is not the cleartext one.
func dialFTP2(t *testing.T, addr string) *ftpClient {
	t.Helper()
	c, e := net.DialTimeout("tcp", addr, 5*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(20 * time.Second))
	f := &ftpClient{t: t, conn: c, r: bufio.NewReader(c)}
	if code, _ := f.read(); code != 220 {
		t.Fatalf("banner %d", code)
	}
	return f
}

func TestFTPSRefusesInjectionAndWeakTLS(t *testing.T) {
	c := ftpsConfig(t, false)
	s, _ := start(t, c)
	addr := s.Addresses()[0]

	// Commands pipelined behind AUTH TLS would be read as if they came over TLS.
	f := dialFTP2(t, addr)
	fmt.Fprintf(f.conn, "AUTH TLS\r\nUSER %s\r\n", c.User)
	if code, _ := f.read(); code != 503 {
		t.Fatalf("pipelined AUTH accepted: %d", code)
	}
	if _, e := f.r.ReadString('\n'); e == nil {
		t.Fatal("connection stayed open after an injection attempt")
	}

	for name, cfg := range map[string]*tls.Config{
		"TLS 1.1":       {InsecureSkipVerify: true, MaxVersion: tls.VersionTLS11},
		"RSA key share": {InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_RSA_WITH_AES_128_GCM_SHA256}},
	} {
		f := dialFTP2(t, addr)
		f.cmd(234, "AUTH TLS")
		if e := tls.Client(f.conn, cfg).Handshake(); e == nil {
			t.Errorf("%s handshake accepted", name)
		}
	}
}

func TestFTPSStartRequirements(t *testing.T) {
	for name, edit := range map[string]func(*server.Config){
		"cleartext acceptance": func(c *server.Config) { c.AcceptCleartext = true },
		"no credentials":       func(c *server.Config) { c.Password = "" },
		"certificate only":     func(c *server.Config) { c.CertFile = "cert.pem" },
		"missing certificate":  func(c *server.Config) { c.CertFile, c.KeyFile = "missing.pem", "missing.key" },
		"reuse opt-out on FTP": func(c *server.Config) { c.Protocol, c.AcceptCleartext, c.AllowNoTLSReuse = server.FTP, true, true },
		"reuse opt-out on HTTPS": func(c *server.Config) {
			c.Protocol, c.Port, c.PassiveMin, c.PassiveMax, c.AllowNoTLSReuse = server.HTTPS, 0, 0, 0, true
		},
		"reuse opt-out on TFTP": func(c *server.Config) {
			c.Protocol, c.User, c.Password, c.AllowNoTLSReuse = server.TFTP, "", "", true
		},
	} {
		c := ftpsConfig(t, false)
		c.Audit, c.Bind, c.Duration = io.Discard, "127.0.0.1", time.Minute
		edit(&c)
		if s, e := server.Start(t.Context(), c); e == nil {
			s.Stop()
			t.Errorf("%s: started", name)
		}
	}
	c := ftpsConfig(t, false)
	c.Audit, c.Bind, c.Duration = io.Discard, "127.0.0.1", time.Minute
	if s, e := server.StartService(t.Context(), c); e == nil {
		s.Stop()
		t.Error("FTPS started as a service")
	}
}

// TestFTPSReuseOptOut covers AllowNoTLSReuse: a data connection that does not resume the control
// connection's TLS session is served, and the session and the transfer say so in the audit log.
func TestFTPSReuseOptOut(t *testing.T) {
	c := ftpsConfig(t, false)
	c.AllowNoTLSReuse = true
	s, log := start(t, c)
	addr := s.Addresses()[0]
	cfg := pinned(s, tls.NewLRUClientSessionCache(4))
	f := dialFTPS(t, s, cfg)
	f.login(c)
	f.cmd(200, "PBSZ 0")
	f.cmd(200, "PROT P")
	// No session cache: the data connection runs a full handshake, as Schannel clients do.
	fresh := pinned(s, nil)
	fresh.ServerName = "schannel-client"
	tc := tls.Client(f.transfer(addr, "RETR top.cfg", 150), fresh)
	got, e := io.ReadAll(tc)
	want, _ := os.ReadFile(filepath.Join(c.Root, "top.cfg"))
	if e != nil || !bytes.Equal(got, want) {
		t.Fatalf("download without session reuse: %v (%d bytes)", e, len(got))
	}
	if code, _ := f.read(); code != 226 {
		t.Fatalf("transfer not completed: %d", code)
	}
	f.cmd(221, "QUIT")
	s.Stop()
	s.Wait()
	for _, want := range []string{`"tls_reuse":"not-required"`, `"tls_resumed":"no"`} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("audit lacks %s", want)
		}
	}
}

func TestFTPSCurlInterop(t *testing.T) {
	curl, e := exec.LookPath("curl")
	if e != nil {
		t.Skip("curl not installed")
	}
	version, _ := exec.Command(curl, "--version").Output()
	t.Logf("%s", bytes.SplitN(version, []byte("\n"), 2)[0])
	// curl built on Schannel (the curl in Windows) starts a new TLS session on each FTPS data
	// connection. The server refuses that by default, and serves it once AllowNoTLSReuse is set.
	schannel := bytes.Contains(version, []byte("Schannel"))
	c := ftpsConfig(t, true)
	c.UploadMax = 1 << 20
	c.AllowNoTLSReuse = schannel
	s, log := start(t, c)
	addr := s.Addresses()[0]
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
	// --insecure because the session certificate is self-signed; the Go tests pin its fingerprint.
	base := []string{"--noproxy", "*", "--silent", "--show-error", "--max-time", "20", "--ssl-reqd", "--insecure", "--user", c.User + ":" + c.Password}
	if schannel {
		strict := ftpsConfig(t, false)
		ss, slog := start(t, strict)
		args := []string{"--noproxy", "*", "--silent", "--max-time", "20", "--ssl-reqd", "--insecure", "--user", strict.User + ":" + strict.Password, "ftp://" + ss.Addresses()[0] + "/top.cfg"}
		if out, e := exec.Command(curl, args...).Output(); e == nil && len(out) > 0 {
			t.Fatal("a client that does not reuse the TLS session was served by default")
		}
		ss.Stop()
		ss.Wait()
		if !strings.Contains(slog.String(), `"reason":"tls-session-not-resumed"`) {
			t.Fatalf("refusal not audited:\n%s", slog)
		}
	}
	for name, mode := range map[string][]string{"epsv": nil, "pasv": {"--disable-epsv"}} {
		args := append(append(append([]string{}, base...), mode...), "ftp://"+addr+"/fw/image.bin")
		out, e := exec.Command(curl, args...).CombinedOutput()
		if e != nil || !bytes.Equal(out, want) {
			// Repeat verbosely so the failure shows the client's TLS backend and the server's reason.
			verbose, _ := exec.Command(curl, append([]string{"--verbose", "--output", os.DevNull}, args...)...).CombinedOutput()
			t.Fatalf("%s download: %v (%d bytes) %.200s\ncurl:\n%s\naudit:\n%s", name, e, len(out), out, verbose, log)
		}
	}
	up := filepath.Join(t.TempDir(), "running.cfg")
	os.WriteFile(up, []byte("config system global\nend\n"), 0600)
	if out, e := exec.Command(curl, append(base, "-T", up, "ftp://"+addr+"/")...).CombinedOutput(); e != nil {
		t.Fatalf("upload: %v %s", e, out)
	}
	if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 {
		t.Fatal(receipts, e)
	}
	// A client that will not use TLS cannot sign in.
	plain := []string{"--noproxy", "*", "--silent", "--max-time", "20", "--user", c.User + ":" + c.Password, "ftp://" + addr + "/top.cfg"}
	if e := exec.Command(curl, plain...).Run(); e == nil {
		t.Fatal("curl signed in without TLS")
	}
}
