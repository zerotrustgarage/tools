package server

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

func httpsConfig(t *testing.T, upload bool) Config {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "images")
	os.MkdirAll(filepath.Join(root, "fw"), 0700)
	os.WriteFile(filepath.Join(root, "fw", "image.bin"), bytes.Repeat([]byte("FGT\x00\xff\r\n"), 3000), 0600)
	os.WriteFile(filepath.Join(root, "top.cfg"), []byte("hostname a\n"), 0600)
	os.WriteFile(filepath.Join(base, "secret"), []byte("outside"), 0600)
	user, pass := Credentials()
	c := Config{Root: root, Protocol: HTTPS, User: user, Password: pass, Bind: "127.0.0.1", Duration: time.Minute}
	if upload {
		c.Upload, c.UploadMax, c.FreeFloor = filepath.Join(base, "collected"), 4096, 1
	}
	return c
}

type httpsSession struct {
	t    *testing.T
	s    *Server
	c    Config
	log  *bytes.Buffer
	addr string
}

func startHTTPS(t *testing.T, c Config) *httpsSession {
	t.Helper()
	log := new(bytes.Buffer)
	c.Audit = log
	s, e := Start(context.Background(), c)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		s.Stop()
		if e := s.Wait(); e != nil {
			t.Error(e)
		}
	})
	return &httpsSession{t: t, s: s, c: c, log: log, addr: s.Addresses()[0]}
}

// records ends the session and returns its audit log.
func (h *httpsSession) records() []audit.Record {
	h.t.Helper()
	h.s.Stop()
	if e := h.s.Wait(); e != nil {
		h.t.Fatal(e)
	}
	var out []audit.Record
	dec := json.NewDecoder(bytes.NewReader(h.log.Bytes()))
	for {
		var r audit.Record
		if e := dec.Decode(&r); e == io.EOF {
			break
		} else if e != nil {
			h.t.Fatal(e)
		}
		out = append(out, r)
	}
	if bytes.Contains(h.log.Bytes(), []byte(h.c.Password)) {
		h.t.Fatal("the password reached the audit log")
	}
	return out
}

// tlsConfig trusts nothing but the session's fingerprint, as a technician comparing it by eye would.
func (h *httpsSession) tlsConfig() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if ColonHex(sum[:]) != h.s.Fingerprint() {
				return errors.New("certificate fingerprint does not match the session")
			}
			return nil
		},
	}
}

func (h *httpsSession) client(edit func(*http.Transport)) *http.Client {
	tr := &http.Transport{TLSClientConfig: h.tlsConfig(), Proxy: nil}
	if edit != nil {
		edit(tr)
	}
	h.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// do sends one request; auth adds Basic credentials, and header holds extra request headers.
func (h *httpsSession) do(cl *http.Client, method, path string, body io.Reader, auth bool, header ...string) (*http.Response, []byte) {
	h.t.Helper()
	req, e := http.NewRequest(method, "https://"+h.addr+path, body)
	if e != nil {
		h.t.Fatal(e)
	}
	if auth {
		req.SetBasicAuth(h.c.User, h.c.Password)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, e := cl.Do(req)
	if e != nil {
		h.t.Fatalf("%s %s: %v", method, path, e)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (h *httpsSession) expect(cl *http.Client, want int, method, path string, auth bool) []byte {
	h.t.Helper()
	resp, b := h.do(cl, method, path, nil, auth)
	if resp.StatusCode != want {
		h.t.Fatalf("%s %s: %d %q, want %d", method, path, resp.StatusCode, b, want)
	}
	if resp.Header.Get("X-ZTG-Notice") != NotValidated {
		h.t.Fatalf("%s %s: no notice header", method, path)
	}
	return b
}

func (h *httpsSession) handshake(edit func(*tls.Config)) (tls.ConnectionState, error) {
	cfg := h.tlsConfig()
	if edit != nil {
		edit(cfg)
	}
	c, e := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", h.addr, cfg)
	if e != nil {
		return tls.ConnectionState{}, e
	}
	defer c.Close()
	return c.ConnectionState(), nil
}

func outcomes(recs []audit.Record) map[string]int {
	seen := map[string]int{}
	for _, r := range recs {
		seen[r.Op+"/"+r.Result+"/"+r.Reason]++
	}
	return seen
}

func TestHTTPSDownloads(t *testing.T) {
	h := startHTTPS(t, httpsConfig(t, false))
	cl := h.client(nil)
	want, _ := os.ReadFile(filepath.Join(h.c.Root, "fw", "image.bin"))

	// Basic auth; a Range header is ignored and the whole file is sent.
	resp, got := h.do(cl, "GET", "/fw/image.bin", nil, true, "Range", "bytes=0-9")
	if resp.StatusCode != 200 || !bytes.Equal(got, want) || resp.ContentLength != int64(len(want)) {
		t.Fatalf("GET %d, %d bytes", resp.StatusCode, len(got))
	}
	for k, v := range map[string]string{"Content-Type": "application/octet-stream", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "X-ZTG-Notice": NotValidated} {
		if resp.Header.Get(k) != v {
			t.Errorf("%s: %q", k, resp.Header.Get(k))
		}
	}
	if resp.Header.Get("Accept-Ranges") != "" || resp.Header.Get("Set-Cookie") != "" || resp.ProtoMajor != 1 || resp.TLS.NegotiatedProtocol == "h2" {
		t.Fatalf("response %s %+v", resp.Proto, resp.Header)
	}
	// The password as the first path segment, for device CLIs that take only a URL; backslashes count
	// as slashes.
	if got := h.expect(cl, 200, "GET", "/"+h.c.Password+"/fw/image.bin", false); !bytes.Equal(got, want) {
		t.Fatal("token download differs")
	}
	if got := h.expect(cl, 200, "GET", "/"+h.c.Password+"/fw%5Cimage.bin", false); !bytes.Equal(got, want) {
		t.Fatal("backslash download differs")
	}
	if got := h.expect(cl, 200, "GET", "/fw/./x/../image.bin", true); !bytes.Equal(got, want) {
		t.Fatal("dot segments")
	}
	resp, got = h.do(cl, "HEAD", "/top.cfg", nil, true)
	if resp.StatusCode != 200 || resp.ContentLength != int64(len("hostname a\n")) || len(got) != 0 {
		t.Fatalf("HEAD %d %d", resp.StatusCode, resp.ContentLength)
	}

	// HTTP/2 is never negotiated, even when the client offers it first.
	h2 := h.client(func(tr *http.Transport) { tr.ForceAttemptHTTP2 = true })
	resp, _ = h.do(h2, "GET", "/top.cfg", nil, true)
	if resp.ProtoMajor != 1 || resp.TLS.NegotiatedProtocol != "http/1.1" {
		t.Fatalf("negotiated %s %q", resp.Proto, resp.TLS.NegotiatedProtocol)
	}
	if _, e := h.handshake(func(c *tls.Config) { c.NextProtos = []string{"h2"} }); e == nil {
		t.Fatal("handshake for HTTP/2 only succeeded")
	}

	recs := h.records()
	if r := recs[0]; r.Op != "session" || r.Reason != "encrypted-session" || r.Options["fingerprint"] != h.s.Fingerprint() || r.Options["fips140_module"] == "" {
		t.Fatalf("first record %+v", r)
	}
	sum := sha256.Sum256(want)
	reads, logins := 0, 0
	for _, r := range recs {
		if r.Protocol != "HTTPS: "+audit.Encrypted {
			t.Fatalf("protocol label %q", r.Protocol)
		}
		switch {
		case r.Op == "read" && r.Result == "complete":
			reads++
			if r.Options["method"] != "GET" {
				t.Fatalf("HEAD recorded as a read: %+v", r)
			}
			if r.Name == "fw/image.bin" && (r.SHA256 != hex.EncodeToString(sum[:]) || r.Bytes != int64(len(want))) {
				t.Fatalf("read record %+v", r)
			}
			if r.Source == "" || r.Local == "" || r.Session == "" || r.Transfer == "" {
				t.Fatalf("read record lacks identity %+v", r)
			}
		case r.Op == "login" && r.Result == "complete":
			logins++
			if r.Options["tls"] == "" || r.Options["cipher"] == "" || r.Options["group"] == "" || r.Options["auth"] == "" {
				t.Fatalf("login record %+v", r)
			}
		}
	}
	// One login per connection: the keep-alive client and the HTTP/2-offering client.
	if reads != 5 || logins != 2 {
		t.Fatalf("%d reads, %d logins", reads, logins)
	}
	if bytes.Contains(h.log.Bytes(), []byte("/"+h.c.Password)) {
		t.Fatal("the token path reached the audit log")
	}
}

func TestHTTPSRefusals(t *testing.T) {
	h := startHTTPS(t, httpsConfig(t, false))
	cl := h.client(nil)
	for _, p := range []string{"/../secret", "/fw/../../secret", "/%2e%2e/secret", "/fw/..%5C..%5Csecret", "/CON", "/fw/a%00b"} {
		h.expect(cl, 403, "GET", p, true)
	}
	h.expect(cl, 403, "HEAD", "/../secret", true)
	// The per-source refusal audit allows ten lines a second; start a fresh second for each group.
	time.Sleep(1100 * time.Millisecond)
	for _, p := range []string{"/", "/fw", "/fw/", "/missing.bin"} {
		h.expect(cl, 404, "GET", p, true)
	}
	time.Sleep(1100 * time.Millisecond)
	for _, m := range []string{"DELETE", "POST", "OPTIONS", "PATCH", "TRACE"} {
		resp, _ := h.do(cl, m, "/top.cfg", nil, true)
		if resp.StatusCode != 405 || resp.Header.Get("Allow") != "GET, HEAD, PUT" {
			t.Fatalf("%s: %d %q", m, resp.StatusCode, resp.Header.Get("Allow"))
		}
	}
	if _, e := os.Stat(filepath.Join(h.c.Root, "top.cfg")); e != nil {
		t.Fatal("a refused method changed the root")
	}
	seen := outcomes(h.records())
	for k, n := range map[string]int{"read/refused/name-policy": 7, "read/refused/folder": 3, "read/refused/not-found": 1, "command/refused/not-permitted": 5} {
		if seen[k] != n {
			t.Errorf("%s: %d records, want %d (%v)", k, seen[k], n, seen)
		}
	}
}

func TestHTTPSSignIn(t *testing.T) {
	defer SetFTPFailureDelay(time.Millisecond)()
	h := startHTTPS(t, httpsConfig(t, false))
	cl := h.client(nil)
	resp, _ := h.do(cl, "GET", "/top.cfg", nil, false)
	if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != `Basic realm="ZTG TFTP"` {
		t.Fatalf("no credentials: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// Browsers, wget and PowerShell send each first request without credentials and add Basic after
	// the 401. Ordinary paths in folders must not count toward the lockout (review finding).
	for i := 0; i < 12; i++ {
		h.expect(cl, 401, "GET", "/fw/image.bin", false)
		h.expect(cl, 404, "GET", "/fw/missing.bin", true)
	}
	time.Sleep(1100 * time.Millisecond) // a fresh second of the per-source refusal audit allowance
	// A wrong password-shaped token and nine wrong passwords make ten failures; the source is then
	// locked out for the rest of the session, right password or not.
	h.expect(cl, 401, "GET", "/AAAAAAAAAAAAAAAAAAAA/top.cfg", false)
	for i := 0; i < 9; i++ {
		req, _ := http.NewRequest("GET", "https://"+h.addr+"/top.cfg", nil)
		req.SetBasicAuth(h.c.User, "wrong-password")
		resp, e := cl.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i, resp.StatusCode)
		}
	}
	h.expect(cl, 403, "GET", "/top.cfg", true)
	h.expect(cl, 403, "GET", "/"+h.c.Password+"/top.cfg", false)

	// Another source is not affected.
	if runtime.GOOS == "linux" {
		other := h.client(func(tr *http.Transport) {
			tr.DialContext = (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2)}}).DialContext
		})
		h.expect(other, 200, "GET", "/top.cfg", true)
	}

	recs := h.records()
	seen := outcomes(recs)
	// Only the ten guesses are failures; the challenged requests are no-credentials (rate limited by the
	// per-source refusal audit allowance, so at least one is recorded).
	if seen["login/refused/bad-credentials"] != 10 || seen["login/refused/no-credentials"] < 1 {
		t.Fatalf("%v", seen)
	}
	for _, r := range recs {
		if r.Op == "login" && r.Result == "refused" && r.Name != "" {
			t.Fatalf("failed login names a path: %+v", r)
		}
	}
	if bytes.Contains(h.log.Bytes(), []byte("wrong-password")) || bytes.Contains(h.log.Bytes(), []byte("wrong-token")) {
		t.Fatal("a failed credential reached the audit log")
	}
}

func TestHTTPSUploads(t *testing.T) {
	h := startHTTPS(t, httpsConfig(t, true))
	cl := h.client(nil)
	payload := []byte("hostname fgt\nset admin-telnet enable\n")
	resp, b := h.do(cl, "PUT", "/fw/backup.cfg", bytes.NewReader(payload), true)
	if resp.StatusCode != 201 {
		t.Fatalf("PUT %d %s", resp.StatusCode, b)
	}
	if _, e := os.Stat(filepath.Join(h.c.Root, "fw", "backup.cfg")); !os.IsNotExist(e) {
		t.Fatal("upload reached the served root")
	}
	// The same name again is a second receipt, never an overwrite, and uploads are never served.
	resp, _ = h.do(cl, "PUT", "/"+h.c.Password+"/fw/backup.cfg", bytes.NewReader(payload), false)
	if resp.StatusCode != 201 {
		t.Fatalf("token PUT %d", resp.StatusCode)
	}
	h.expect(cl, 404, "GET", "/fw/backup.cfg", true)
	receipts, e := store.List(h.c.Upload, 10)
	if e != nil || len(receipts) != 2 || receipts[0].Name != "fw/backup.cfg" || receipts[0].Bytes != int64(len(payload)) || receipts[0].StoredAs == receipts[1].StoredAs {
		t.Fatal(receipts, e)
	}
	// Over the cap: by declared length before any byte is read, and while streaming without one.
	resp, _ = h.do(cl, "PUT", "/big.bin", bytes.NewReader(make([]byte, 5000)), true)
	if resp.StatusCode != 413 {
		t.Fatalf("declared oversize %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("PUT", "https://"+h.addr+"/big2.bin", io.MultiReader(bytes.NewReader(make([]byte, 5000))))
	req.SetBasicAuth(h.c.User, h.c.Password)
	if resp, e := cl.Do(req); e == nil {
		resp.Body.Close()
		if resp.StatusCode != 413 {
			t.Fatalf("streamed oversize %d", resp.StatusCode)
		}
	}
	h.expect(cl, 403, "PUT", "/../escape.cfg", true)
	if receipts, _ = store.List(h.c.Upload, 10); len(receipts) != 2 {
		t.Fatal("a refused upload was committed")
	}

	recs := h.records()
	seen := outcomes(recs)
	if seen["write/complete/"] != 2 || seen["write/refused/too-large"] != 2 || seen["write/refused/name-policy"] != 1 {
		t.Fatalf("%v", seen)
	}
	sum := sha256.Sum256(payload)
	for _, r := range recs {
		if r.Op == "write" && r.Result == "complete" && (r.SHA256 != hex.EncodeToString(sum[:]) || r.StoredAs == "" || r.Options["method"] != "PUT") {
			t.Fatalf("write record %+v", r)
		}
	}

	// Without a drop box, PUT is refused.
	h = startHTTPS(t, httpsConfig(t, false))
	h.expect(h.client(nil), 403, "PUT", "/x.cfg", true)
	if seen = outcomes(h.records()); seen["write/refused/write-disabled"] != 1 {
		t.Fatalf("%v", seen)
	}
}

func TestHTTPSManifest(t *testing.T) {
	c := httpsConfig(t, false)
	image, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
	sum := sha256.Sum256(image)
	c.Manifest = filepath.Join(t.TempDir(), "manifest.json")
	os.WriteFile(c.Manifest, []byte(`{"files":{"fw/image.bin":"`+hex.EncodeToString(sum[:])+`"}}`), 0600)
	h := startHTTPS(t, c)
	cl := h.client(nil)
	if got := h.expect(cl, 200, "GET", "/fw/image.bin", true); !bytes.Equal(got, image) {
		t.Fatal("approved image differs")
	}
	h.expect(cl, 403, "GET", "/top.cfg", true)
	h.expect(cl, 403, "GET", "/missing.bin", true)
	h.expect(cl, 404, "GET", "/fw", true)
	seen := outcomes(h.records())
	if seen["read/complete/"] != 1 || seen["read/refused/access-denied"] != 2 {
		t.Fatalf("%v", seen)
	}
}

func TestHTTPSAllowlistAndSessionEnd(t *testing.T) {
	c := httpsConfig(t, false)
	c.Allow = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	h := startHTTPS(t, c)
	if _, e := h.handshake(nil); e == nil {
		t.Fatal("a source outside the allowlist completed a handshake")
	}
	recs := h.records()
	if r := recs[len(recs)-1]; r.Op != "connect" || r.Reason != "outside-allowlist" {
		t.Fatalf("%+v", r)
	}

	// Ending the session cuts a download in progress and closes every connection.
	c = httpsConfig(t, false)
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
	os.WriteFile(filepath.Join(c.Root, "big.bin"), big, 0600)
	h = startHTTPS(t, c)
	cl := h.client(nil)
	req, _ := http.NewRequest("GET", "https://"+h.addr+"/big.bin", nil)
	req.SetBasicAuth(c.User, c.Password)
	resp, e := cl.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := io.ReadFull(resp.Body, make([]byte, 64<<10)); e != nil {
		t.Fatal(e)
	}
	h.s.Stop()
	if got, e := io.ReadAll(resp.Body); e == nil && len(got)+64<<10 == len(big) {
		t.Fatal("download completed after the session ended")
	}
	resp.Body.Close()
	if _, e := h.handshake(nil); e == nil {
		t.Fatal("handshake after the session ended")
	}
	if seen := outcomes(h.records()); seen["read/aborted/session-ended"] != 1 {
		t.Fatalf("%v", seen)
	}
}

// TestHTTPSTLSPolicy shows the server refuses what FIPS 140-3 mode and the session policy exclude. The
// Go client in this process runs in FIPS 140-3 mode too and may refuse first, so the same checks also
// run through OpenSSL when it is installed, where only the server can refuse.
func TestHTTPSTLSPolicy(t *testing.T) {
	h := startHTTPS(t, httpsConfig(t, false))
	for name, edit := range map[string]func(*tls.Config){
		"TLS 1.1": func(c *tls.Config) { c.MaxVersion = tls.VersionTLS11 },
		"RSA kex": func(c *tls.Config) {
			c.MaxVersion, c.CipherSuites = tls.VersionTLS12, []uint16{tls.TLS_RSA_WITH_AES_128_GCM_SHA256}
		},
		"X25519 only": func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519} },
	} {
		if _, e := h.handshake(edit); e == nil {
			t.Errorf("%s: handshake succeeded", name)
		}
	}
	for _, v := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		cs, e := h.handshake(func(c *tls.Config) { c.MinVersion, c.MaxVersion = v, v })
		if e != nil || cs.CurveID != tls.CurveP256 && cs.CurveID != tls.CurveP384 {
			t.Fatalf("%s: %v %v", tls.VersionName(v), e, cs.CurveID)
		}
	}
	for _, id := range h.s.tlsConfig.CipherSuites {
		if !strings.HasPrefix(tls.CipherSuiteName(id), "TLS_ECDHE_") || !strings.Contains(tls.CipherSuiteName(id), "_GCM_") {
			t.Fatalf("suite %s offered", tls.CipherSuiteName(id))
		}
	}

	if openssl, e := exec.LookPath("openssl"); e == nil {
		run := func(args ...string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, openssl, append([]string{"s_client", "-connect", h.addr}, args...)...)
			cmd.Stdin = strings.NewReader("")
			out, e := cmd.CombinedOutput()
			return string(out), e
		}
		for name, args := range map[string][]string{
			"TLS 1.1":           {"-tls1_1", "-cipher", "DEFAULT@SECLEVEL=0"},
			"RSA key exchange":  {"-tls1_2", "-cipher", "AES128-GCM-SHA256"},
			"CBC suite":         {"-tls1_2", "-cipher", "ECDHE-ECDSA-AES128-SHA256"},
			"X25519 in TLS 1.3": {"-tls1_3", "-groups", "X25519"},
			"X25519 in TLS 1.2": {"-tls1_2", "-groups", "X25519"},
		} {
			// An alert in the output means the server answered and refused; a local failure would not
			// show one.
			if out, e := run(args...); e == nil || !strings.Contains(out, "alert") {
				t.Errorf("OpenSSL %s: %v\n%s", name, e, out)
			}
		}
		for name, args := range map[string][]string{
			"TLS 1.2 ECDHE-ECDSA AES-GCM": {"-tls1_2", "-cipher", "ECDHE-ECDSA-AES128-GCM-SHA256"},
			"TLS 1.3":                     {"-tls1_3"},
		} {
			if out, e := run(args...); e != nil {
				t.Errorf("OpenSSL %s refused: %v\n%s", name, e, out)
			}
		}
	}
	if seen := outcomes(h.records()); seen["connect/refused/tls-handshake-failed"] == 0 {
		t.Fatalf("handshake failures were not audited: %v", seen)
	}
}

// writeCertificate writes a self-signed certificate and its key for the technician's-certificate path.
func writeCertificate(t *testing.T, key crypto.Signer) (certFile, keyFile string, der []byte) {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "technician"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	var e error
	var pkcs8 []byte
	// An RSA-1024 key is outside FIPS 140-3; making the fixture is the test's business, refusing it is
	// the server's.
	fips140.WithoutEnforcement(func() {
		if der, e = x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key); e == nil {
			pkcs8, e = x509.MarshalPKCS8PrivateKey(key)
		}
	})
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0600)
	return certFile, keyFile, der
}

func TestHTTPSTechnicianCertificate(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c := httpsConfig(t, false)
	var der []byte
	c.CertFile, c.KeyFile, der = writeCertificate(t, ec)
	h := startHTTPS(t, c)
	sum := sha256.Sum256(der)
	if h.s.Fingerprint() != ColonHex(sum[:]) {
		t.Fatalf("fingerprint %s", h.s.Fingerprint())
	}
	h.expect(h.client(nil), 200, "GET", "/top.cfg", true)

	var weak *rsa.PrivateKey
	var e error
	fips140.WithoutEnforcement(func() { weak, e = rsa.GenerateKey(rand.Reader, 1024) })
	if e != nil {
		t.Fatal(e)
	}
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	for name, key := range map[string]crypto.Signer{"RSA-1024": weak, "Ed25519": edKey} {
		c := httpsConfig(t, false)
		c.Audit = io.Discard
		c.CertFile, c.KeyFile, _ = writeCertificate(t, key)
		if s, e := Start(context.Background(), c); e == nil {
			s.Stop()
			s.Wait()
			t.Errorf("%s certificate accepted", name)
		} else {
			t.Logf("%s refused: %v", name, e)
		}
	}
}

func TestHTTPSCurlInterop(t *testing.T) {
	curl, e := exec.LookPath("curl")
	if e != nil {
		t.Skip("curl not installed")
	}
	c := httpsConfig(t, true)
	c.UploadMax = 1 << 20
	h := startHTTPS(t, c)
	// curl checks a pin of the session key even with -k, which skips only the chain check: the same
	// trust a technician gets by comparing the fingerprint.
	leaf, _ := x509.ParseCertificate(h.s.tlsConfig.Certificates[0].Certificate[0])
	pin := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	base := []string{"--noproxy", "*", "--silent", "--show-error", "--fail", "--max-time", "20", "-k", "--pinnedpubkey", "sha256//" + base64.StdEncoding.EncodeToString(pin[:])}
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
	for name, args := range map[string][]string{
		"basic": {"--user", c.User + ":" + c.Password, "https://" + h.addr + "/fw/image.bin"},
		"token": {"https://" + h.addr + "/" + c.Password + "/fw/image.bin"},
	} {
		out, e := exec.Command(curl, append(append([]string{}, base...), args...)...).Output()
		if e != nil || !bytes.Equal(out, want) {
			t.Fatalf("%s download: %v (%d bytes)", name, e, len(out))
		}
	}
	up := filepath.Join(t.TempDir(), "running.cfg")
	os.WriteFile(up, []byte("config system global\nend\n"), 0600)
	if out, e := exec.Command(curl, append(append([]string{}, base...), "--user", c.User+":"+c.Password, "-T", up, "https://"+h.addr+"/")...).CombinedOutput(); e != nil {
		t.Fatalf("upload: %v %s", e, out)
	}
	if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 || receipts[0].Name != "running.cfg" {
		t.Fatal(receipts, e)
	}
	if e := exec.Command(curl, append(append([]string{}, base...), "--user", c.User+":wrong", "https://"+h.addr+"/top.cfg")...).Run(); e == nil {
		t.Fatal("curl signed in with a wrong password")
	}
	bad := append([]string{}, base...)
	bad[len(bad)-1] = "sha256//" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	if e := exec.Command(curl, append(bad, "--user", c.User+":"+c.Password, "https://"+h.addr+"/top.cfg")...).Run(); e == nil {
		t.Fatal("curl accepted a different key")
	}
}

// FuzzHTTPSPath covers the path handling that runs before sign-in (the token split) and after it.
func FuzzHTTPSPath(f *testing.F) {
	for _, s := range []string{"/", "/a/b", "/tok/fw/image.bin", "/../x", "/a/../../b", "\\..\\x", "/%2e%2e/x", "//x", "/a/./b/", "/CON/x", "/a\x00b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		token, rest, ok := splitToken(p)
		if ok && (token == "" || strings.ContainsAny(token, "/\\")) {
			t.Fatalf("token %q", token)
		}
		for _, q := range []string{p, rest} {
			n, e := servedPath(q)
			if e != nil || n == "" {
				continue
			}
			if c, e := store.Name(n); e != nil || c != n || strings.HasPrefix(n, "/") {
				t.Fatalf("%q resolved to %q", q, n)
			}
			for _, seg := range strings.Split(n, "/") {
				if seg == ".." || seg == "." || seg == "" {
					t.Fatalf("%q resolved to %q", q, n)
				}
			}
		}
	})
}
