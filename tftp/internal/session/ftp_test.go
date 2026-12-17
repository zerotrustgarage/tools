package session

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
)

func TestFTPSessionCredentialsAndRisk(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "images")
	os.Mkdir(root, 0700)
	s := New()
	r := Request{Root: root, Bind: "127.0.0.1", Port: 0, Minutes: 1, Protocol: "ftp"}
	if e := s.Start(context.Background(), r); e == nil || !strings.Contains(e.Error(), "cleartext") {
		t.Fatalf("started without accepting the cleartext risk: %v", e)
	}
	r.AcceptCleartext = true
	if e := s.Start(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	defer s.Stop()
	v := s.Snapshot()
	if v.Protocol != "ftp" || !strings.HasPrefix(v.User, "ztg-") || len(v.Password) != 20 {
		t.Fatalf("snapshot %+v", v)
	}
	if len(v.Records) == 0 || v.Records[0].Reason != "cleartext-risk-accepted" || v.Records[0].Options["accepted_by"] == "" {
		t.Fatalf("records %+v", v.Records)
	}

	// The shown credentials work; a login proves the session is serving FTP.
	c, e := net.DialTimeout("tcp", v.Addresses[0], 5*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	rd := bufio.NewReader(c)
	expect := func(code string) {
		t.Helper()
		line, e := rd.ReadString('\n')
		if e != nil || !strings.HasPrefix(line, code+" ") {
			t.Fatalf("want %s, got %q %v", code, line, e)
		}
	}
	expect("220")
	fmt.Fprintf(c, "USER %s\r\n", v.User)
	expect("331")
	fmt.Fprintf(c, "PASS %s\r\n", v.Password)
	expect("230")

	s.Stop()
	v2 := s.Snapshot()
	if v2.Running || v2.User != "" || v2.Password != "" {
		t.Fatalf("credentials outlived the session: %+v", v2)
	}
	var out bytes.Buffer
	if e = s.Export(&out); e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(out.Bytes(), []byte(v.Password)) {
		t.Fatal("password in exported audit")
	}
	if !bytes.Contains(out.Bytes(), []byte(audit.FTP)) || bytes.Contains(out.Bytes(), []byte(audit.TFTP)) {
		t.Fatal("FTP session audit carries the wrong protocol label")
	}
}

// TestFTPSReuseOptOutReachesTheServer checks that the desktop's FTPS opt-out is passed to the server,
// shown in the snapshot and recorded in the session audit record, and is refused for other modes.
func TestFTPSReuseOptOutReachesTheServer(t *testing.T) {
	root := filepath.Join(t.TempDir(), "images")
	os.Mkdir(root, 0700)
	s := New()
	r := Request{Root: root, Bind: "127.0.0.1", Port: 0, Minutes: 1, Protocol: "sftp", AllowNoTLSReuse: true}
	if e := s.Start(context.Background(), r); e == nil {
		s.Stop()
		t.Fatal("SFTP started with the FTPS-only opt-out")
	}
	r.Protocol = "ftps"
	if e := s.Start(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	defer s.Stop()
	v := s.Snapshot()
	if !v.NoTLSReuse || len(v.Records) == 0 || v.Records[0].Options["tls_reuse"] != "not-required" {
		t.Fatalf("snapshot %+v", v)
	}
}
