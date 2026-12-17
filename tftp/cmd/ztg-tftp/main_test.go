package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/client"
	"github.com/zerotrustgarage/tools/tftp/internal/server"
)

func TestCLICommands(t *testing.T) {
	for _, args := range [][]string{{}, {"--help"}, {"serve", "--help"}, {"get", "--help"}, {"put", "--help"}, {"findings", "--help"}, {"version"}} {
		var out bytes.Buffer
		if e := run(context.Background(), args, &out, &out); e != nil || out.Len() == 0 {
			t.Fatalf("%v: %v %q", args, e, out.String())
		}
	}
	for _, args := range [][]string{{"invalid"}, {"serve"}, {"get", "localhost"}, {"put"}, {"get", "--for", "0s", "localhost", "x"}} {
		if e := run(context.Background(), args, io.Discard, io.Discard); e == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestFindingsCommand(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	drop := filepath.Join(base, "collected")
	os.Mkdir(root, 0700)
	s, e := server.Start(context.Background(), server.Config{Root: root, Upload: drop, FreeFloor: 1, Duration: time.Minute, Bind: "127.0.0.1", Audit: io.Discard})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Stop(); s.Wait() }()
	body := "password 0 DO-NOT-PRINT\n"
	_, e = client.Put(context.Background(), client.Config{Address: s.Addresses()[0], Name: "router.cfg", Timeout: 1}, strings.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e = run(context.Background(), []string{"findings", drop}, &out, io.Discard); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out.String(), "DO-NOT-PRINT") || !strings.Contains(out.String(), "cleartext-password") {
		t.Fatal("invalid findings output", out.String())
	}
}
func TestDownloadCommitAndFailure(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.Mkdir(root, 0700)
	os.WriteFile(filepath.Join(root, "image"), []byte("firmware"), 0600)
	s, e := server.Start(context.Background(), server.Config{Root: root, Bind: "127.0.0.1", Duration: time.Minute, Audit: io.Discard})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Stop(); s.Wait() }()
	host, port, _ := net.SplitHostPort(s.Addresses()[0])
	dest := filepath.Join(base, "download")
	args := []string{"get", "--port", port, "--timeout", "1", host, "image", dest}
	if e = run(context.Background(), args, io.Discard, io.Discard); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(dest)
	if e != nil || string(b) != "firmware" {
		t.Fatalf("%q %v", b, e)
	}
	if e = run(context.Background(), args, io.Discard, io.Discard); e == nil {
		t.Fatal("overwrote destination")
	}
	b, _ = os.ReadFile(dest)
	if string(b) != "firmware" {
		t.Fatal("changed destination")
	}
	missing := filepath.Join(base, "missing")
	args[len(args)-2] = "absent"
	args[len(args)-1] = missing
	if e = run(context.Background(), args, io.Discard, io.Discard); e == nil {
		t.Fatal("missing file succeeded")
	}
	if _, e = os.Stat(missing); !os.IsNotExist(e) {
		t.Fatal("partial destination exists")
	}
	entries, _ := os.ReadDir(base)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".ztg-tftp-") {
			t.Fatal("temporary download leaked")
		}
	}
}
func TestAuditContainmentAndFiniteSessions(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{{"serve", "--audit-dir", root, root}, {"serve", "--for", "0s", "--audit-dir", filepath.Join(t.TempDir(), "audit"), root}} {
		if e := run(context.Background(), args, io.Discard, io.Discard); e == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestServeFTPRequiresAcceptance(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.Mkdir(root, 0700)
	for _, args := range [][]string{
		{"serve", "--protocol", "ftp", root},
		{"serve", "--protocol", "gopher", root},
		{"serve", "--accept-cleartext", root},
		{"serve", "--passive-ports", "50000-50010", root},
		{"serve", "--protocol", "ftp", "--accept-cleartext", "--passive-ports", "50000", root},
		{"serve", "--protocol", "ftp", "--accept-cleartext", "--passive-ports", "80-90", "--bind", "127.0.0.1", "--port", "0", root},
	} {
		var errOut bytes.Buffer
		if e := run(context.Background(), args, io.Discard, &errOut); e == nil {
			t.Fatalf("accepted %v", args)
		}
		if args[2] == "ftp" && !strings.Contains(errOut.String(), "cleartext") {
			t.Fatalf("%v: no cleartext warning in %q", args, errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	args := []string{"serve", "--protocol", "ftp", "--accept-cleartext", "--bind", "127.0.0.1", "--port", "0", "--for", "300ms", "--audit-dir", filepath.Join(base, "audit"), root}
	if e := run(context.Background(), args, &out, &errOut); e != nil {
		t.Fatal(e, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "One-time user: ztg-") || !strings.Contains(text, "One-time password: ") || !strings.Contains(text, "never use for CUI") {
		t.Fatal(text)
	}
	password := strings.TrimSpace(strings.SplitN(strings.SplitN(text, "One-time password: ", 2)[1], "\n", 2)[0])
	logged, e := os.ReadFile(filepath.Join(base, "audit", "audit.jsonl"))
	if e != nil || !bytes.Contains(logged, []byte("cleartext-risk-accepted")) || bytes.Contains(logged, []byte(password)) {
		t.Fatalf("audit %q %v", logged, e)
	}
}

// TestWarningPointsToEncryptedModes keeps the TFTP warning honest (design section 14): it names the
// encrypted modes ZTG TFTP provides, and the encrypted modes always carry the not-validated notice.
func TestWarningPointsToEncryptedModes(t *testing.T) {
	for _, want := range []string{"no authentication or encryption", "Never use for CUI", "--protocol scp, sftp, https or ftps"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning %q lacks %q", warning, want)
		}
	}
	for _, want := range []string{"not FedRAMP authorized", "validated for CMMC", "FIPS 140-3 approved algorithms"} {
		if !strings.Contains(server.NotValidated, want) {
			t.Fatalf("notice %q lacks %q", server.NotValidated, want)
		}
	}
	var out, errOut bytes.Buffer
	if e := run(context.Background(), []string{"help"}, &out, &errOut); e != nil || !strings.Contains(out.String(), "not FedRAMP authorized") {
		t.Fatalf("help lacks the notice: %v %q", e, out.String())
	}
}

func TestServeEncryptedPrintsNoticeAndFingerprint(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.Mkdir(root, 0700)
	for _, args := range [][]string{
		{"serve", "--protocol", "ftps", "--accept-cleartext", root},
		{"serve", "--protocol", "https", "--passive-ports", "50000-50010", root},
		{"serve", "--protocol", "tftp", "--cert", "c.pem", "--key", "k.pem", root},
		{"serve", "--protocol", "sftp", "--allow-no-tls-reuse", root},
		{"serve", "--protocol", "tftp", "--allow-no-tls-reuse", root},
	} {
		if e := run(context.Background(), args, io.Discard, io.Discard); e == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	var out, errOut bytes.Buffer
	args := []string{"serve", "--protocol", "ftps", "--bind", "127.0.0.1", "--port", "0", "--for", "300ms", "--audit-dir", filepath.Join(base, "audit"), root}
	if e := run(context.Background(), args, &out, &errOut); e != nil {
		t.Fatal(e, errOut.String())
	}
	for _, want := range []string{"Protocol: FTPS (encrypted; FIPS 140-3 mode", "Fingerprint (SHA-256): ", "Not FedRAMP authorized", "One-time password: "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(errOut.String(), server.NotValidated) {
		t.Error("the notice was not shown before the session started")
	}
	if strings.Contains(out.String(), "TLS session reuse") {
		t.Error("TLS session reuse is relaxed by default")
	}
	out.Reset()
	args = []string{"serve", "--protocol", "ftps", "--allow-no-tls-reuse", "--bind", "127.0.0.1", "--port", "0", "--for", "300ms", "--audit-dir", filepath.Join(base, "audit-relaxed"), root}
	if e := run(context.Background(), args, &out, &errOut); e != nil {
		t.Fatal(e, errOut.String())
	}
	if !strings.Contains(out.String(), "TLS session reuse: not required") {
		t.Errorf("the relaxed TLS session reuse is not shown:\n%s", out.String())
	}
}
