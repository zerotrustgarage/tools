package server_test

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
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

	"golang.org/x/crypto/ssh"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/server"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

func sshConfig(t *testing.T, protocol string, upload bool) server.Config {
	t.Helper()
	c := ftpConfig(t, upload)
	c.Protocol, c.AcceptCleartext, c.AcceptedBy = protocol, false, "tech"
	return c
}

type sshLogin struct {
	client      *ssh.Client
	banner      string
	fingerprint string
}

func dialSSH(addr, user, password string, edit func(*ssh.ClientConfig)) (sshLogin, error) {
	var l sshLogin
	cc := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			l.fingerprint = ssh.FingerprintSHA256(k)
			return nil
		},
		BannerCallback: func(m string) error { l.banner += m; return nil },
		Timeout:        10 * time.Second,
	}
	if edit != nil {
		edit(cc)
	}
	var e error
	l.client, e = ssh.Dial("tcp", addr, cc)
	return l, e
}

func mustDial(t *testing.T, addr string, c server.Config) sshLogin {
	t.Helper()
	l, e := dialSSH(addr, c.User, c.Password, nil)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { l.client.Close() })
	return l
}

// command starts one exec on a new session channel and returns its pipes.
type command struct {
	session *ssh.Session
	in      io.WriteCloser
	out     *bufio.Reader
}

func startCommand(t *testing.T, client *ssh.Client, line string) (*command, error) {
	t.Helper()
	s, e := client.NewSession()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if e = s.Start(line); e != nil {
		return nil, e
	}
	return &command{session: s, in: in, out: bufio.NewReader(out)}, nil
}

func (c *command) exit() int {
	e := c.session.Wait()
	var x *ssh.ExitError
	if errors.As(e, &x) {
		return x.ExitStatus()
	}
	if e != nil {
		return -1
	}
	return 0
}

func readLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	s, e := r.ReadString('\n')
	if e != nil {
		t.Fatalf("read line: %v (%q)", e, s)
	}
	return strings.TrimSuffix(s, "\n")
}

func ack(t *testing.T, r *bufio.Reader) {
	t.Helper()
	b, e := r.ReadByte()
	if e != nil || b != 0 {
		rest, _ := r.ReadString('\n')
		t.Fatalf("ack %d %v %q", b, e, rest)
	}
}

// scpGet plays the sink side of scp -f and returns the file and its C line.
func scpGet(t *testing.T, client *ssh.Client, line string) ([]byte, string) {
	t.Helper()
	c, e := startCommand(t, client, line)
	if e != nil {
		t.Fatal(e)
	}
	c.in.Write([]byte{0})
	header := readLine(t, c.out)
	if strings.HasPrefix(header, "T") {
		c.in.Write([]byte{0})
		header = readLine(t, c.out)
	}
	f := strings.SplitN(header, " ", 3)
	if len(f) != 3 || f[0] != "C0644" {
		t.Fatalf("C line %q", header)
	}
	size, _ := strconv.Atoi(f[1])
	c.in.Write([]byte{0})
	data := make([]byte, size)
	if _, e := io.ReadFull(c.out, data); e != nil {
		t.Fatal(e)
	}
	ack(t, c.out)
	c.in.Write([]byte{0})
	c.in.Close()
	if status := c.exit(); status != 0 {
		t.Fatalf("%s exited %d", line, status)
	}
	return data, header
}

// scpPut plays the source side of scp -t for one file.
func scpPut(t *testing.T, client *ssh.Client, line, name string, data []byte) int {
	t.Helper()
	c, e := startCommand(t, client, line)
	if e != nil {
		t.Fatal(e)
	}
	ack(t, c.out)
	fmt.Fprintf(c.in, "T1700000000 0 1700000000 0\n")
	ack(t, c.out)
	fmt.Fprintf(c.in, "C0600 %d %s\n", len(data), name)
	ack(t, c.out)
	c.in.Write(data)
	c.in.Write([]byte{0})
	ack(t, c.out)
	c.in.Close()
	return c.exit()
}

// scpRefusal runs a command and returns the first status byte and its message.
func scpRefusal(t *testing.T, client *ssh.Client, line string, sinkFirst bool) (byte, string, int) {
	t.Helper()
	c, e := startCommand(t, client, line)
	if e != nil {
		t.Fatal(e)
	}
	if sinkFirst {
		c.in.Write([]byte{0})
	}
	b, e := c.out.ReadByte()
	if e != nil {
		t.Fatalf("%s: %v", line, e)
	}
	msg, _ := c.out.ReadString('\n')
	c.in.Close()
	return b, msg, c.exit()
}

func TestSSHAlgorithmsArePinned(t *testing.T) {
	c := sshConfig(t, server.SFTP, false)
	s, log := start(t, c)
	addr := s.Addresses()[0]

	// Read the server's KEXINIT directly, so the check does not depend on what a client library offers.
	lists, conn := kexInit(t, addr)
	conn.Close()
	want := map[int][]string{
		0: {"ecdh-sha2-nistp256", "ecdh-sha2-nistp384", "ecdh-sha2-nistp521"},
		1: {"ecdsa-sha2-nistp256"},
		2: {"aes128-ctr", "aes192-ctr", "aes256-ctr"},
		3: {"aes128-ctr", "aes192-ctr", "aes256-ctr"},
		4: {"hmac-sha2-256-etm@openssh.com", "hmac-sha2-512-etm@openssh.com", "hmac-sha2-256", "hmac-sha2-512"},
		5: {"hmac-sha2-256-etm@openssh.com", "hmac-sha2-512-etm@openssh.com", "hmac-sha2-256", "hmac-sha2-512"},
	}
	for i, names := range want {
		got := []string{}
		for _, n := range lists[i] {
			// Strict key exchange and extension negotiation are markers, not algorithms.
			if !strings.HasPrefix(n, "kex-strict-") && !strings.HasPrefix(n, "ext-info-") {
				got = append(got, n)
			}
		}
		if strings.Join(got, ",") != strings.Join(names, ",") {
			t.Errorf("list %d offers %v, want %v", i, lists[i], names)
		}
	}

	// A client offering only algorithms outside the approved set is refused during key exchange.
	for name, offer := range map[string][]string{
		"curve25519 only": {"curve25519-sha256", "ecdsa-sha2-nistp256", "aes128-ctr", "hmac-sha2-256"},
		"chacha20 only":   {"ecdh-sha2-nistp256", "ecdsa-sha2-nistp256", "chacha20-poly1305@openssh.com", "hmac-sha2-256"},
		"AES-GCM only":    {"ecdh-sha2-nistp256", "ecdsa-sha2-nistp256", "aes128-gcm@openssh.com", "hmac-sha2-256"},
		"ML-KEM only":     {"mlkem768x25519-sha256", "ecdsa-sha2-nistp256", "aes128-ctr", "hmac-sha2-256"},
		"SHA-1 MAC only":  {"ecdh-sha2-nistp256", "ecdsa-sha2-nistp256", "aes128-ctr", "hmac-sha1"},
	} {
		_, conn := kexInit(t, addr)
		conn.Write(kexInitPacket(offer))
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, e := io.Copy(io.Discard, conn); e != nil {
			t.Errorf("%s: connection was not closed: %v", name, e)
		}
		conn.Close()
	}
	// The same through a client library: AES-GCM and ML-KEM are allowed by x/crypto in FIPS mode,
	// but this server never negotiates them.
	for name, edit := range map[string]func(*ssh.ClientConfig){
		"gcm":   func(cc *ssh.ClientConfig) { cc.Ciphers = []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM} },
		"mlkem": func(cc *ssh.ClientConfig) { cc.KeyExchanges = []string{ssh.KeyExchangeMLKEM768X25519} },
	} {
		if l, e := dialSSH(addr, c.User, c.Password, edit); e == nil {
			l.client.Close()
			t.Errorf("%s: connected", name)
		}
	}
	failed := 0
	for _, r := range records(t, s, log) {
		if r.Op == "connect" && r.Reason == "handshake-failed" {
			failed++
		}
	}
	if failed < 5 {
		t.Fatalf("%d handshake-failed records", failed)
	}
}

// kexInit exchanges versions and returns the name-lists of the server's first KEXINIT.
func kexInit(t *testing.T, addr string) ([][]string, net.Conn) {
	t.Helper()
	conn, e := net.DialTimeout("tcp", addr, 5*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "SSH-2.0-ZTG-test\r\n")
	r := bufio.NewReader(conn)
	if v := readLine(t, r); v != "SSH-2.0-ZTG-TFTP\r" {
		t.Fatalf("version %q", v)
	}
	var head [5]byte
	if _, e := io.ReadFull(r, head[:]); e != nil {
		t.Fatal(e)
	}
	body := make([]byte, binary.BigEndian.Uint32(head[:4])-1)
	if _, e := io.ReadFull(r, body); e != nil {
		t.Fatal(e)
	}
	payload := body[:len(body)-int(head[4])]
	if payload[0] != 20 {
		t.Fatalf("message %d is not KEXINIT", payload[0])
	}
	p := payload[17:]
	var lists [][]string
	for i := 0; i < 10; i++ {
		n := binary.BigEndian.Uint32(p)
		lists = append(lists, strings.Split(string(p[4:4+n]), ","))
		p = p[4+n:]
	}
	return lists, conn
}

// kexInitPacket builds an unencrypted KEXINIT offering one kex, host key, cipher and MAC each.
func kexInitPacket(offer []string) []byte {
	payload := append([]byte{20}, make([]byte, 16)...)
	for _, l := range []string{offer[0], offer[1], offer[2], offer[2], offer[3], offer[3], "none", "none", "", ""} {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(l)))
		payload = append(payload, l...)
	}
	payload = append(payload, 0, 0, 0, 0, 0)
	pad := 8 - (len(payload)+5)%8
	if pad < 4 {
		pad += 8
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(1+len(payload)+pad))
	b = append(b, byte(pad))
	b = append(b, payload...)
	return append(b, make([]byte, pad)...)
}

func TestSSHLogin(t *testing.T) {
	defer server.SetFTPFailureDelay(time.Millisecond)()
	c := sshConfig(t, server.SCP, false)
	s, log := start(t, c)
	addr := s.Addresses()[0]
	l := mustDial(t, addr, c)
	if l.fingerprint != s.Fingerprint() || !strings.HasPrefix(l.fingerprint, "SHA256:") {
		t.Fatalf("host key %s, session shows %s", l.fingerprint, s.Fingerprint())
	}
	if !strings.Contains(l.banner, server.NotValidated) || !strings.Contains(l.banner, "SCP mode") {
		t.Fatalf("banner %q", l.banner)
	}
	if string(l.client.ServerVersion()) != "SSH-2.0-ZTG-TFTP" {
		t.Fatal(string(l.client.ServerVersion()))
	}
	l.client.Close()

	// Three wrong passwords end the connection; a fourth is never asked for.
	tries := 0
	_, e := dialSSH(addr, c.User, "", func(cc *ssh.ClientConfig) {
		cc.Auth = []ssh.AuthMethod{ssh.RetryableAuthMethod(ssh.PasswordCallback(func() (string, error) {
			tries++
			return "wrong-password", nil
		}), 10)}
	})
	if e == nil || tries != 3 {
		t.Fatalf("wrong passwords: %v after %d tries", e, tries)
	}
	if _, e = dialSSH(addr, "someone-else", c.Password, nil); e == nil {
		t.Fatal("wrong user name accepted")
	}
	// Public key sign-in is not offered.
	key, _ := ssh.NewSignerFromKey(mustKey(t))
	if _, e = dialSSH(addr, c.User, "", func(cc *ssh.ClientConfig) { cc.Auth = []ssh.AuthMethod{ssh.PublicKeys(key)} }); e == nil {
		t.Fatal("public key accepted")
	}

	recs := records(t, s, log)
	first := recs[0]
	if first.Op != "session" || first.Reason != "encrypted-session" || first.Options["fingerprint"] != s.Fingerprint() || first.Options["fips140_module"] == "" {
		t.Fatalf("first record %+v", first)
	}
	failed, ok := 0, 0
	for _, r := range recs {
		if r.Protocol != "SCP: "+audit.Encrypted {
			t.Fatalf("protocol label %q", r.Protocol)
		}
		if r.Op == "login" && r.Reason == "bad-credentials" {
			failed++
		}
		if r.Op == "login" && r.Result == "complete" && r.Options["user"] == c.User {
			ok++
		}
	}
	if failed != 4 || ok != 1 {
		t.Fatalf("%d failed and %d successful login records", failed, ok)
	}
	if bytes.Contains(log.Bytes(), []byte(c.Password)) || bytes.Contains(log.Bytes(), []byte("wrong-password")) {
		t.Fatal("a password reached the audit log")
	}
}

func TestSCPSession(t *testing.T) {
	c := sshConfig(t, server.SCP, true)
	s, log := start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))

	got, header := scpGet(t, l.client, "scp -f fw/image.bin")
	if !bytes.Equal(got, want) || header != fmt.Sprintf("C0644 %d image.bin", len(want)) {
		t.Fatalf("download %d bytes, header %q", len(got), header)
	}
	if got, _ = scpGet(t, l.client, "scp -v -p -f '/fw/image.bin'"); !bytes.Equal(got, want) {
		t.Fatal("download with -p differs")
	}

	// Uploads land in the drop box: into a folder target under their own name, or under the target name.
	payload := []byte("hostname fgt\nset admin-telnet enable\n")
	if status := scpPut(t, l.client, "scp -t /", "running.cfg", payload); status != 0 {
		t.Fatalf("upload exited %d", status)
	}
	if status := scpPut(t, l.client, "scp -d -t fw", "a.cfg", payload); status != 0 {
		t.Fatalf("upload exited %d", status)
	}
	if status := scpPut(t, l.client, "scp -t fw/backup.cfg", "ignored.cfg", payload); status != 0 {
		t.Fatalf("upload exited %d", status)
	}
	receipts, e := store.List(c.Upload, 10)
	names := map[string]bool{}
	for _, r := range receipts {
		names[r.Name] = r.Bytes == int64(len(payload))
	}
	if e != nil || !names["running.cfg"] || !names["fw/a.cfg"] || !names["fw/backup.cfg"] {
		t.Fatal(receipts, e)
	}
	if _, e := os.Stat(filepath.Join(c.Root, "running.cfg")); !os.IsNotExist(e) {
		t.Fatal("upload reached the served root")
	}

	// Refusals: recursion, traversal, folders, names the source sends, oversized files.
	if b, msg, status := scpRefusal(t, l.client, "scp -r -f fw", false); b != 2 || !strings.Contains(msg, "recursive") || status != 1 {
		t.Fatalf("scp -r: %d %q %d", b, msg, status)
	}
	for _, bad := range []string{"../secret", "/../secret", "fw/../../secret", "fw", "missing.bin"} {
		if b, msg, status := scpRefusal(t, l.client, "scp -f "+bad, true); b != 1 || status != 1 {
			t.Fatalf("scp -f %s: %d %q %d", bad, b, msg, status)
		}
	}
	time.Sleep(1100 * time.Millisecond) // a fresh second of the per-source refusal audit allowance
	cmd, e := startCommand(t, l.client, "scp -t /")
	if e != nil {
		t.Fatal(e)
	}
	ack(t, cmd.out)
	fmt.Fprintf(cmd.in, "C0644 5000 big.bin\n")
	if b, _ := cmd.out.ReadByte(); b != 1 {
		t.Fatalf("oversized file got %d", b)
	}
	cmd.out.ReadString('\n')
	fmt.Fprintf(cmd.in, "D0755 0 sub\n")
	if b, _ := cmd.out.ReadByte(); b != 2 {
		t.Fatalf("folder got %d", b)
	}
	cmd.in.Close()
	if cmd.exit() != 1 {
		t.Fatal("refused upload exited 0")
	}

	time.Sleep(1100 * time.Millisecond)
	// Nothing but scp runs, and no terminal, shell, subsystem or forwarding is offered.
	if _, e := startCommand(t, l.client, "ls -la"); e == nil {
		t.Fatal("ls ran")
	}
	sess, _ := l.client.NewSession()
	if e := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); e == nil {
		t.Fatal("pty granted")
	}
	if e := sess.Shell(); e == nil {
		t.Fatal("shell started")
	}
	sess.Close()
	sess, _ = l.client.NewSession()
	if e := sess.RequestSubsystem("sftp"); e == nil {
		t.Fatal("SCP mode started the sftp subsystem")
	}
	sess.Close()
	if conn, e := l.client.Dial("tcp", "127.0.0.1:22"); e == nil {
		conn.Close()
		t.Fatal("direct-tcpip accepted")
	}
	if ln, e := l.client.Listen("tcp", "127.0.0.1:0"); e == nil {
		ln.Close()
		t.Fatal("tcpip-forward accepted")
	}
	l.client.Close()

	recs := records(t, s, log)
	seen := map[string]bool{}
	sum := sha256.Sum256(want)
	upSum := sha256.Sum256(payload)
	for _, r := range recs {
		seen[r.Op+"/"+r.Result+"/"+r.Reason] = true
		if r.Op == "read" && r.Result == "complete" && (r.SHA256 != hex.EncodeToString(sum[:]) || r.Bytes != int64(len(want)) || r.Name != "fw/image.bin") {
			t.Fatalf("read record %+v", r)
		}
		if r.Op == "write" && r.Result == "complete" && (r.SHA256 != hex.EncodeToString(upSum[:]) || r.StoredAs == "") {
			t.Fatalf("write record %+v", r)
		}
	}
	for _, k := range []string{"read/complete/", "write/complete/", "read/refused/name-policy", "read/refused/is-a-folder", "read/refused/not-found", "write/refused/too-large", "write/refused/recursive-copy", "command/refused/not-permitted"} {
		if !seen[k] {
			t.Errorf("no %s record", k)
		}
	}
	commands := map[string]bool{}
	for _, r := range recs {
		if r.Op == "command" {
			commands[r.Name] = true
		}
	}
	for _, k := range []string{"scp -r -f fw", "ls -la", "pty-req", "shell", "subsystem sftp", "channel direct-tcpip", "tcpip-forward"} {
		if !commands[k] {
			t.Errorf("no command record for %q (have %v)", k, commands)
		}
	}
}

func TestSCPUploadsNeedDropBox(t *testing.T) {
	c := sshConfig(t, server.SCP, false)
	s, log := start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	if b, msg, status := scpRefusal(t, l.client, "scp -t /", false); b != 1 || !strings.Contains(msg, "not enabled") || status != 1 {
		t.Fatalf("%d %q %d", b, msg, status)
	}
	l.client.Close()
	found := false
	for _, r := range records(t, s, log) {
		found = found || r.Op == "write" && r.Reason == "write-disabled"
	}
	if !found {
		t.Fatal("no write-disabled record")
	}
}

// sftpClient is a minimal version 3 client for the tests.
type sftpClient struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Reader
	id  uint32
	s   *ssh.Session
}

func openSFTP(t *testing.T, client *ssh.Client) *sftpClient {
	t.Helper()
	s, e := client.NewSession()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if e = s.RequestSubsystem("sftp"); e != nil {
		t.Fatal(e)
	}
	c := &sftpClient{t: t, in: in, out: bufio.NewReader(out), s: s}
	in.Write(server.EncodeSFTPRequest(server.SFTPRequest{Type: 1, Flags: 3}))
	typ, body := c.read()
	if typ != 2 || binary.BigEndian.Uint32(body) != 3 || len(body) != 4 {
		t.Fatalf("VERSION %d %x", typ, body)
	}
	return c
}

func (c *sftpClient) read() (byte, []byte) {
	c.t.Helper()
	var l [4]byte
	if _, e := io.ReadFull(c.out, l[:]); e != nil {
		c.t.Fatal(e)
	}
	b := make([]byte, binary.BigEndian.Uint32(l[:]))
	if _, e := io.ReadFull(c.out, b); e != nil {
		c.t.Fatal(e)
	}
	return b[0], b[1:]
}

// call sends one request and returns the reply type and the body after the request ID.
func (c *sftpClient) call(p server.SFTPRequest) (byte, []byte) {
	c.t.Helper()
	c.id++
	p.ID = c.id
	c.in.Write(server.EncodeSFTPRequest(p))
	typ, body := c.read()
	if binary.BigEndian.Uint32(body) != c.id {
		c.t.Fatalf("reply to %d answers %d", c.id, binary.BigEndian.Uint32(body))
	}
	return typ, body[4:]
}

// status expects a STATUS reply and returns its code and message.
func (c *sftpClient) status(p server.SFTPRequest) (uint32, string) {
	c.t.Helper()
	typ, body := c.call(p)
	if typ != 101 {
		c.t.Fatalf("type %d request got reply %d, want STATUS", p.Type, typ)
	}
	n := binary.BigEndian.Uint32(body[4:])
	return binary.BigEndian.Uint32(body), string(body[8 : 8+n])
}

func (c *sftpClient) handle(p server.SFTPRequest) string {
	c.t.Helper()
	typ, body := c.call(p)
	if typ != 102 {
		c.t.Fatalf("type %d request for %q got reply %d %q", p.Type, p.Path, typ, body)
	}
	return string(body[4:])
}

func (c *sftpClient) data(h string, off uint64, n uint32) ([]byte, uint32) {
	c.t.Helper()
	typ, body := c.call(server.SFTPRequest{Type: 5, Path: h, Offset: off, Length: n})
	switch typ {
	case 103:
		return body[4 : 4+binary.BigEndian.Uint32(body)], 0
	case 101:
		return nil, binary.BigEndian.Uint32(body)
	}
	c.t.Fatalf("READ got %d", typ)
	return nil, 0
}

func (c *sftpClient) names(h string) ([]string, uint32) {
	c.t.Helper()
	typ, body := c.call(server.SFTPRequest{Type: 12, Path: h})
	if typ == 101 {
		return nil, binary.BigEndian.Uint32(body)
	}
	if typ != 104 {
		c.t.Fatalf("READDIR got %d", typ)
	}
	count := binary.BigEndian.Uint32(body)
	p := body[4:]
	str := func() string {
		n := binary.BigEndian.Uint32(p)
		s := string(p[4 : 4+n])
		p = p[4+n:]
		return s
	}
	var out []string
	for i := uint32(0); i < count; i++ {
		name, long := str(), str()
		if !strings.HasSuffix(long, " "+name) {
			c.t.Fatalf("long name %q", long)
		}
		out = append(out, name)
		flags := binary.BigEndian.Uint32(p)
		p = p[4+8+4+8:] // flags, size, permissions, times
		if flags != 0x0d {
			c.t.Fatalf("attribute flags %x", flags)
		}
	}
	return out, 0
}

func TestSFTPSession(t *testing.T) {
	c := sshConfig(t, server.SFTP, true)
	s, log := start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	if !strings.Contains(l.banner, "SFTP mode") {
		t.Fatal(l.banner)
	}
	f := openSFTP(t, l.client)
	want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))

	if typ, body := f.call(server.SFTPRequest{Type: 16, Path: "."}); typ != 104 || !bytes.Contains(body, []byte("\x00\x00\x00\x01/")) {
		t.Fatalf("REALPATH %d %q", typ, body)
	}
	if typ, body := f.call(server.SFTPRequest{Type: 16, Path: "/fw/../fw/./image.bin"}); typ != 104 || !bytes.Contains(body, []byte("/fw/image.bin")) {
		t.Fatalf("REALPATH %d %q", typ, body)
	}
	typ, body := f.call(server.SFTPRequest{Type: 17, Path: "/fw/image.bin"})
	if typ != 105 || binary.BigEndian.Uint64(body[4:]) != uint64(len(want)) {
		t.Fatalf("STAT %d %x", typ, body)
	}
	for _, bad := range []string{"missing", "../secret", "/../secret"} {
		if code, _ := f.status(server.SFTPRequest{Type: 17, Path: bad}); code != 2 {
			t.Fatalf("STAT %s: %d", bad, code)
		}
	}

	// Listing shows the served folder only.
	h := f.handle(server.SFTPRequest{Type: 11, Path: "/"})
	names, _ := f.names(h)
	if strings.Join(names, ",") != "fw,top.cfg" {
		t.Fatalf("listing %v", names)
	}
	if _, code := f.names(h); code != 1 {
		t.Fatal("second READDIR is not EOF")
	}
	if code, _ := f.status(server.SFTPRequest{Type: 4, Path: h}); code != 0 {
		t.Fatal(code)
	}

	// A sequential download, as clients pipeline it, with one oversized request capped at 64 KiB.
	h = f.handle(server.SFTPRequest{Type: 3, Path: "/fw/image.bin", Flags: 1})
	var got []byte
	for {
		b, code := f.data(h, uint64(len(got)), 1<<20)
		if code == 1 {
			break
		}
		if len(b) > 64<<10 {
			t.Fatalf("READ returned %d bytes", len(b))
		}
		got = append(got, b...)
	}
	if _, code := f.data(h, uint64(len(got))+1<<20, 10); code != 1 {
		t.Fatal("read past the end is not EOF")
	}
	if code, _ := f.status(server.SFTPRequest{Type: 4, Path: h}); code != 0 || !bytes.Equal(got, want) {
		t.Fatalf("download %d bytes", len(got))
	}
	// Out-of-order reads are served; the record then carries no digest.
	h = f.handle(server.SFTPRequest{Type: 3, Path: "fw/image.bin", Flags: 1})
	if b, _ := f.data(h, 100, 50); !bytes.Equal(b, want[100:150]) {
		t.Fatal("random read differs")
	}
	if b, _ := f.data(h, 0, 10); !bytes.Equal(b, want[:10]) {
		t.Fatal("random read differs")
	}
	typ, body = f.call(server.SFTPRequest{Type: 8, Path: h})
	if typ != 105 || binary.BigEndian.Uint64(body[4:]) != uint64(len(want)) {
		t.Fatal("FSTAT", typ)
	}
	f.status(server.SFTPRequest{Type: 4, Path: h})

	// Upload: sequential writes, committed on CLOSE into the drop box.
	payload := []byte("hostname fgt\nset admin-telnet enable\n")
	h = f.handle(server.SFTPRequest{Type: 3, Path: "/fw/backup.cfg", Flags: 0x02 | 0x08 | 0x10})
	for _, part := range [][]byte{payload[:10], payload[10:]} {
		off := uint64(bytes.Index(payload, part))
		if code, _ := f.status(server.SFTPRequest{Type: 6, Path: h, Offset: off, Data: part}); code != 0 {
			t.Fatal("WRITE", code)
		}
	}
	if code, msg := f.status(server.SFTPRequest{Type: 4, Path: h}); code != 0 {
		t.Fatal("CLOSE", code, msg)
	}
	receipts, e := store.List(c.Upload, 10)
	if e != nil || len(receipts) != 1 || receipts[0].Name != "fw/backup.cfg" || receipts[0].Bytes != int64(len(payload)) {
		t.Fatal(receipts, e)
	}
	if _, e := os.Stat(filepath.Join(c.Root, "fw", "backup.cfg")); !os.IsNotExist(e) {
		t.Fatal("upload reached the served root")
	}
	// Out-of-order and oversized uploads are never committed.
	h = f.handle(server.SFTPRequest{Type: 3, Path: "gap.cfg", Flags: 0x02 | 0x08})
	if code, msg := f.status(server.SFTPRequest{Type: 6, Path: h, Offset: 10, Data: []byte("x")}); code != 4 || msg != "out-of-order writes are not supported" {
		t.Fatal(code, msg)
	}
	if code, _ := f.status(server.SFTPRequest{Type: 4, Path: h}); code != 4 {
		t.Fatal("out-of-order upload closed cleanly")
	}
	h = f.handle(server.SFTPRequest{Type: 3, Path: "big.bin", Flags: 0x02 | 0x08 | 0x20})
	if code, _ := f.status(server.SFTPRequest{Type: 6, Path: h, Data: make([]byte, 5000)}); code != 4 {
		t.Fatal("oversized write accepted")
	}
	if code, _ := f.status(server.SFTPRequest{Type: 4, Path: h}); code != 4 {
		t.Fatal("oversized upload closed cleanly")
	}
	if receipts, _ = store.List(c.Upload, 10); len(receipts) != 1 {
		t.Fatal("a refused upload was committed")
	}

	time.Sleep(1100 * time.Millisecond) // a fresh second of the per-source refusal audit allowance
	// Every change operation is refused and nothing changes.
	for _, p := range []server.SFTPRequest{
		{Type: 13, Path: "/top.cfg"}, {Type: 18, Path: "/top.cfg", Target: "/x.cfg"}, {Type: 14, Path: "/new"},
		{Type: 15, Path: "/fw"}, {Type: 9, Path: "/top.cfg"}, {Type: 20, Path: "/l", Target: "/top.cfg"},
		{Type: 3, Path: "/top.cfg", Flags: 0x01 | 0x02 | 0x08}, {Type: 3, Path: "/top.cfg", Flags: 0x02 | 0x04 | 0x08},
	} {
		if code, _ := f.status(p); code != 3 {
			t.Fatalf("type %d got %d", p.Type, code)
		}
	}
	if code, _ := f.status(server.SFTPRequest{Type: 200, Target: "posix-rename@openssh.com"}); code != 8 {
		t.Fatal("EXTENDED", code)
	}
	if _, e := os.Stat(filepath.Join(c.Root, "top.cfg")); e != nil {
		t.Fatal("top.cfg changed")
	}
	time.Sleep(1100 * time.Millisecond)
	for _, bad := range []string{"../secret", "/fw/../../secret"} {
		if code, _ := f.status(server.SFTPRequest{Type: 3, Path: bad, Flags: 1}); code != 3 {
			t.Fatalf("OPEN %s: %d", bad, code)
		}
	}
	if code, _ := f.status(server.SFTPRequest{Type: 3, Path: "/missing", Flags: 1}); code != 2 {
		t.Fatal("missing file")
	}
	// At most 16 open handles.
	for i := 0; i < 16; i++ {
		f.handle(server.SFTPRequest{Type: 3, Path: "top.cfg", Flags: 1})
	}
	if code, msg := f.status(server.SFTPRequest{Type: 3, Path: "top.cfg", Flags: 1}); code != 4 || !strings.Contains(msg, "handles") {
		t.Fatal("17th handle", code, msg)
	}
	// SFTP mode never runs scp.
	if _, e := startCommand(t, l.client, "scp -f top.cfg"); e == nil {
		t.Fatal("SFTP mode ran scp")
	}
	// An oversized packet closes the channel.
	f.in.Write([]byte{0, 0x10, 0, 0, 3})
	if _, e := f.out.ReadByte(); e == nil {
		t.Fatal("channel stayed open after an oversized packet")
	}
	l.client.Close()

	recs := records(t, s, log)
	seen := map[string]bool{}
	sum := sha256.Sum256(want)
	reads := 0
	for _, r := range recs {
		if r.Protocol != "SFTP: "+audit.Encrypted {
			t.Fatalf("protocol label %q", r.Protocol)
		}
		seen[r.Op+"/"+r.Result+"/"+r.Reason] = true
		if r.Op == "read" && r.Name == "fw/image.bin" {
			reads++
			if reads == 1 && (r.Result != "complete" || r.SHA256 != hex.EncodeToString(sum[:]) || r.Bytes != int64(len(want))) {
				t.Fatalf("sequential read record %+v", r)
			}
			if reads == 2 && (r.SHA256 != "" || r.Bytes != 60 || r.Options["reads"] == "") {
				t.Fatalf("random read record %+v", r)
			}
		}
		if r.Op == "list" && (r.Name != "/" || r.Options["entries"] != "2") {
			t.Fatalf("list record %+v", r)
		}
		if r.Op == "write" && r.Result == "complete" && (r.StoredAs == "" || r.Bytes != int64(len(payload))) {
			t.Fatalf("write record %+v", r)
		}
	}
	for _, k := range []string{"list/complete/", "read/complete/", "write/complete/", "write/aborted/out-of-order-write", "write/refused/too-large", "command/refused/not-permitted", "command/refused/unsupported", "read/refused/name-policy", "read/refused/not-found", "read/refused/too-many-handles", "read/aborted/connection-lost"} {
		if !seen[k] {
			t.Errorf("no %s record", k)
		}
	}
}

func TestSFTPUploadsNeedDropBox(t *testing.T) {
	c := sshConfig(t, server.SFTP, false)
	s, log := start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	f := openSFTP(t, l.client)
	if code, msg := f.status(server.SFTPRequest{Type: 3, Path: "x.cfg", Flags: 0x02 | 0x08}); code != 3 || !strings.Contains(msg, "not enabled") {
		t.Fatal(code, msg)
	}
	l.client.Close()
	found := false
	for _, r := range records(t, s, log) {
		found = found || r.Op == "write" && r.Reason == "write-disabled"
	}
	if !found {
		t.Fatal("no write-disabled record")
	}
}

func TestSSHAllowlistAndSessionEnd(t *testing.T) {
	c := sshConfig(t, server.SFTP, false)
	c.Allow = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	s, log := start(t, c)
	conn, e := net.Dial("tcp", s.Addresses()[0])
	if e != nil {
		t.Fatal(e)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if n, _ := conn.Read(make([]byte, 64)); n != 0 {
		t.Fatal("refused source received a version line")
	}
	conn.Close()
	recs := records(t, s, log)
	if r := recs[len(recs)-1]; r.Op != "connect" || r.Reason != "outside-allowlist" {
		t.Fatalf("%+v", r)
	}

	// Ending the session closes signed-in connections, mid-transfer or idle.
	c = sshConfig(t, server.SFTP, true)
	s, log = start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	f := openSFTP(t, l.client)
	f.handle(server.SFTPRequest{Type: 3, Path: "pending.cfg", Flags: 0x02 | 0x08})
	done := make(chan error, 1)
	go func() { done <- l.client.Wait() }()
	s.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connection stayed open after the session ended")
	}
	aborted := false
	for _, r := range records(t, s, log) {
		aborted = aborted || r.Op == "write" && r.Result == "aborted" && r.Reason == "session-ended"
	}
	if receipts, _ := store.List(c.Upload, 10); !aborted || len(receipts) != 0 {
		t.Fatal("pending upload was not discarded and audited", aborted, receipts)
	}
}

// mustKey makes a throwaway client key, used only to show that public key sign-in is refused.
func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	return k
}

// TestOpenSSHInterop drives the OpenSSH scp (legacy protocol, -O) and sftp clients when installed.
// The test binary itself answers the password prompt (see TestMain), so no TTY or sshpass is needed.
func TestOpenSSHInterop(t *testing.T) {
	scp, e1 := exec.LookPath("scp")
	sftp, e2 := exec.LookPath("sftp")
	if e1 != nil || e2 != nil {
		t.Skip("OpenSSH scp and sftp not installed")
	}
	askpass, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	env := func(c server.Config) []string {
		return append(os.Environ(), askpassEnv+"="+c.Password, "SSH_ASKPASS="+askpass, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=:0", "HOME="+dir)
	}
	opts := func(port string) []string {
		return []string{"-F", "/dev/null", "-P", port, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
			"-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password", "-o", "NumberOfPasswordPrompts=1", "-o", "ConnectTimeout=10"}
	}
	run := func(c server.Config, name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Env, cmd.Stdin = env(c), nil
		out, e := cmd.CombinedOutput()
		return string(out), e
	}

	t.Run("scp", func(t *testing.T) {
		c := sshConfig(t, server.SCP, true)
		c.UploadMax = 1 << 20
		s, _ := start(t, c)
		_, port, _ := net.SplitHostPort(s.Addresses()[0])
		want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
		dst := filepath.Join(dir, "image.bin")
		if out, e := run(c, scp, append(opts(port), "-O", "-p", c.User+"@127.0.0.1:fw/image.bin", dst)...); e != nil {
			t.Fatalf("download: %v %s", e, out)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
			t.Fatal("download differs")
		}
		up := filepath.Join(dir, "running.cfg")
		os.WriteFile(up, []byte("config system global\nend\n"), 0600)
		if out, e := run(c, scp, append(opts(port), "-O", up, c.User+"@127.0.0.1:/")...); e != nil {
			t.Fatalf("upload: %v %s", e, out)
		}
		if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 || receipts[0].Name != "running.cfg" {
			t.Fatal(receipts, e)
		}
		if out, e := run(c, scp, append(opts(port), "-O", "-r", c.User+"@127.0.0.1:fw", dir)...); e == nil || !strings.Contains(out, "recursive") {
			t.Fatalf("scp -r: %v %s", e, out)
		}
		// OpenSSH 9 and later use SFTP unless -O is given; SCP mode does not serve it.
		if _, e := run(c, scp, append(opts(port), c.User+"@127.0.0.1:top.cfg", dir)...); e == nil {
			t.Fatal("scp without -O succeeded in SCP mode")
		}
	})

	t.Run("sftp", func(t *testing.T) {
		c := sshConfig(t, server.SFTP, true)
		c.UploadMax = 1 << 20
		s, _ := start(t, c)
		_, port, _ := net.SplitHostPort(s.Addresses()[0])
		want, _ := os.ReadFile(filepath.Join(c.Root, "fw", "image.bin"))
		up := filepath.Join(dir, "backup.cfg")
		os.WriteFile(up, []byte("config system global\nend\n"), 0600)
		dst := filepath.Join(dir, "sftp-image.bin")
		batch := filepath.Join(dir, "batch")
		// sftp batch files treat a backslash as an escape, so Windows paths are written with forward slashes.
		os.WriteFile(batch, []byte("ls -l /\ncd fw\nget image.bin "+filepath.ToSlash(dst)+"\nput "+filepath.ToSlash(up)+"\n-rm image.bin\n-mkdir x\n-rename image.bin y\n"), 0600)
		// BatchMode=no must come before -b, which would otherwise turn password prompts off.
		args := append(opts(port), "-v", "-o", "BatchMode=no", "-b", batch, c.User+"@127.0.0.1")
		out, e := run(c, sftp, args...)
		if e != nil {
			t.Fatalf("sftp: %v %s", e, out)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
			t.Fatal("download differs")
		}
		if receipts, e := store.List(c.Upload, 10); e != nil || len(receipts) != 1 || receipts[0].Name != "fw/backup.cfg" {
			t.Fatal(receipts, e)
		}
		if !strings.Contains(out, "top.cfg") || !strings.Contains(out, s.Fingerprint()) {
			t.Fatalf("listing or host key fingerprint missing: %s", out)
		}
		if _, e := os.Stat(filepath.Join(c.Root, "fw", "image.bin")); e != nil {
			t.Fatal("rm or rename changed the served root")
		}
		for _, algo := range []string{"kex: algorithm: ecdh-sha2-nistp", "cipher: aes", "MAC: hmac-sha2-"} {
			if !strings.Contains(out, algo) {
				t.Errorf("negotiation does not show %q", algo)
			}
		}
	})
}

// TestSFTPBoundsUploadsAndAuditsLookups covers the security review findings: open uploads reserve
// drop box space, so a channel holds at most two and idle ones are discarded; refused lookups are
// audited; a read closed partway is not recorded as complete.
func TestSFTPBoundsUploadsAndAuditsLookups(t *testing.T) {
	defer server.SetSFTPWriteIdle(200 * time.Millisecond)()
	c := sshConfig(t, server.SFTP, true)
	s, log := start(t, c)
	l := mustDial(t, s.Addresses()[0], c)
	f := openSFTP(t, l.client)
	create := uint32(0x02 | 0x08)
	f.handle(server.SFTPRequest{Type: 3, Path: "a.cfg", Flags: create})
	f.handle(server.SFTPRequest{Type: 3, Path: "b.cfg", Flags: create})
	if code, msg := f.status(server.SFTPRequest{Type: 3, Path: "c.cfg", Flags: create}); code != 4 || !strings.Contains(msg, "Close an upload") {
		t.Fatalf("third open upload: %d %s", code, msg)
	}
	time.Sleep(300 * time.Millisecond)
	// The idle uploads are discarded before this request, so a new one fits.
	f.handle(server.SFTPRequest{Type: 3, Path: "c.cfg", Flags: create})

	if code, _ := f.status(server.SFTPRequest{Type: 17, Path: "/no/such.bin"}); code != 2 {
		t.Fatalf("stat of a missing name: %d", code)
	}
	h := f.handle(server.SFTPRequest{Type: 3, Path: "/fw/image.bin", Flags: 1})
	if b, _ := f.data(h, 0, 100); len(b) != 100 {
		t.Fatalf("read %d bytes", len(b))
	}
	f.status(server.SFTPRequest{Type: 4, Path: h})
	l.client.Close()

	seen := map[string]int{}
	for _, r := range records(t, s, log) {
		seen[r.Op+"/"+r.Result+"/"+r.Reason]++
	}
	for k, n := range map[string]int{"write/aborted/upload-idle": 2, "write/refused/too-many-uploads": 1, "stat/refused/not-found": 1, "read/aborted/partial-read": 1} {
		if seen[k] != n {
			t.Errorf("%s: %d records, want %d (%v)", k, seen[k], n, seen)
		}
	}
}
