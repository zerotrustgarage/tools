package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

// SSH limits (T9 and T11, design section 19). They match FTP mode so a technician meets one set of rules.
const (
	sshLoginWindow  = 60 * time.Second
	sshIdle         = 5 * time.Minute
	sshMaxAuthTries = 3
	sshMaxSessions  = 4 // concurrent session channels on one connection
	sshVersion      = "SSH-2.0-ZTG-TFTP"
)

// The only algorithms the server offers. x/crypto/ssh in FIPS 140-3 mode still allows
// mlkem768x25519-sha256 and AES-GCM with its own nonce handling, neither of which is clearly
// approved for this module, so the lists are pinned to ECDH on NIST curves, AES-CTR and HMAC-SHA-2.
var (
	sshKeyExchanges = []string{ssh.KeyExchangeECDHP256, ssh.KeyExchangeECDHP384, ssh.KeyExchangeECDHP521}
	sshCiphers      = []string{ssh.CipherAES128CTR, ssh.CipherAES192CTR, ssh.CipherAES256CTR}
	sshMACs         = []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM, ssh.HMACSHA256, ssh.HMACSHA512}
)

// sshState holds the SSH server configuration of an SCP or SFTP session (T9 and T11, section 19).
type sshState struct {
	config *ssh.ServerConfig
}

// prepareSSH makes a fresh ECDSA P-256 host key for this session and the server configuration shared by
// every connection. Each connection completes a copy with a password callback bound to its own audit
// context; no other sign-in method is configured, so public key, keyboard-interactive and "none" fail.
func (s *Server) prepareSSH() error {
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return e
	}
	signer, e := ssh.NewSignerFromKey(key)
	if e != nil {
		return e
	}
	c := &ssh.ServerConfig{
		Config:        ssh.Config{KeyExchanges: sshKeyExchanges, Ciphers: sshCiphers, MACs: sshMACs},
		MaxAuthTries:  sshMaxAuthTries,
		ServerVersion: sshVersion,
		BannerCallback: func(ssh.ConnMetadata) string {
			return sshBanner(s.config.Protocol)
		},
	}
	c.AddHostKey(signer)
	s.fingerprint = ssh.FingerprintSHA256(signer.PublicKey())
	s.ssh = &sshState{config: c}
	return nil
}

// sshBanner is shown before sign-in. It carries NotValidated, which every encrypted mode must state.
func sshBanner(p string) string {
	return fmt.Sprintf("ZTG TFTP in %s mode. The password and files are encrypted in transit. Uploads go to a private drop box.\r\n%s\r\n", Name(p), NotValidated)
}

// acceptSSH serves SCP or SFTP on one listener. acceptTCP calls s.wg.Done when the listener closes.
func (s *Server) acceptSSH(ctx context.Context, ln *net.TCPListener) {
	s.acceptTCP(ctx, ln, nil, func(c *net.TCPConn, peer netip.AddrPort) {
		k := &sshConn{s: s, ctx: ctx, peer: peer, local: c.LocalAddr().(*net.TCPAddr).AddrPort(), started: time.Now()}
		k.serve(c)
	})
}

// sshNetConn bounds the handshake and sign-in with one fixed deadline, then closes a connection
// that stays silent for sshIdle. x/crypto/ssh reads continuously, so the read deadline renews on
// every read once idle mode is on; a client receiving a download still sends window adjustments.
type sshNetConn struct {
	*net.TCPConn
	idle atomic.Bool
}

func (c *sshNetConn) Read(b []byte) (int, error) {
	if c.idle.Load() {
		c.TCPConn.SetReadDeadline(time.Now().Add(sshIdle))
	}
	return c.TCPConn.Read(b)
}

func (c *sshNetConn) Write(b []byte) (int, error) {
	if c.idle.Load() {
		c.TCPConn.SetWriteDeadline(time.Now().Add(sshIdle))
	}
	return c.TCPConn.Write(b)
}

// sshConn is one SSH connection and its audit context.
type sshConn struct {
	s           *Server
	ctx         context.Context
	peer, local netip.AddrPort
	started     time.Time
	failures    int
}

func (k *sshConn) base(op, name string) audit.Record {
	return audit.Record{Session: k.s.id, Transfer: ID(), Op: op, Source: k.peer.String(), Local: k.local.String(), Name: name, Result: "refused"}
}

// finish writes a record. Refusals that moved no data share the per-source refusal limit, like FTP.
func (k *sshConn) finish(r *audit.Record, started time.Time) {
	r.DurationMS = time.Since(started).Milliseconds()
	if r.Result == "refused" && r.Bytes == 0 {
		ok, n := k.s.guard.Audit(k.peer.Addr().Unmap(), time.Now())
		if !ok {
			return
		}
		r.Suppressed = n
	}
	k.s.record(*r)
}

// refuse audits a refused request that has no file behind it.
func (k *sshConn) refuse(op, name, reason string, options map[string]string) {
	r := k.base(op, name)
	r.Reason, r.Options = reason, options
	k.finish(&r, time.Now())
}

func (k *sshConn) serve(c *net.TCPConn) {
	stop := context.AfterFunc(k.ctx, func() { c.Close() })
	defer stop()
	nc := &sshNetConn{TCPConn: c}
	c.SetDeadline(k.started.Add(sshLoginWindow))
	config := *k.s.ssh.config
	config.PasswordCallback = k.login
	conn, chans, global, e := ssh.NewServerConn(nc, &config)
	if e != nil {
		k.handshakeFailed(e)
		return
	}
	defer conn.Close()
	// Switch to the idle limit. Setting the deadline (rather than clearing it) also bounds a read
	// that x/crypto/ssh already started under the sign-in deadline.
	nc.idle.Store(true)
	c.SetReadDeadline(time.Now().Add(sshIdle))
	c.SetWriteDeadline(time.Time{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		k.globalRequests(global)
	}()
	var active atomic.Int32
	for nch := range chans {
		kind := nch.ChannelType()
		if kind != "session" {
			nch.Reject(ssh.Prohibited, "Only file transfer is permitted.")
			k.refuse("command", "channel "+printable(kind, 64), "not-permitted", nil)
			continue
		}
		if active.Load() >= sshMaxSessions {
			nch.Reject(ssh.ResourceShortage, "Too many sessions on this connection.")
			k.refuse("command", "channel session", "too-many-sessions", nil)
			continue
		}
		ch, reqs, e := nch.Accept()
		if e != nil {
			continue
		}
		active.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer active.Add(-1)
			k.session(ch, reqs)
		}()
	}
	conn.Close()
	wg.Wait()
}

// handshakeFailed audits a connection that never signed in. Failed passwords already have login
// records; the error text names the algorithms each side offered, which explains a device that
// supports none of the approved ones.
func (k *sshConn) handshakeFailed(e error) {
	if k.ctx.Err() != nil {
		return
	}
	reason := "handshake-failed"
	var auth *ssh.ServerAuthError
	switch {
	case errors.As(e, &auth):
		if k.failures > 0 {
			return
		}
		reason = "login-incomplete"
	case errors.Is(e, os.ErrDeadlineExceeded):
		reason = "login-timeout"
	case errors.Is(e, io.EOF):
		reason = "closed-before-login"
	}
	k.refuse("connect", "", reason, map[string]string{"detail": printable(e.Error(), 400)})
}

// login checks the one-time credentials. Fixed-length digests compare in constant time; neither
// value is ever logged.
func (k *sshConn) login(m ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
	user := m.User()
	gotUser, wantUser := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(k.s.config.User))
	gotPass, wantPass := sha256.Sum256(password), sha256.Sum256([]byte(k.s.config.Password))
	match := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) & subtle.ConstantTimeCompare(gotPass[:], wantPass[:])
	r := k.base("login", "")
	r.Options = map[string]string{"user": printable(user, 128)}
	if match == 1 {
		r.Result = "complete"
		k.finish(&r, k.started)
		return &ssh.Permissions{}, nil
	}
	k.failures++
	r.Reason = "bad-credentials"
	k.finish(&r, k.started)
	select {
	case <-time.After(ftpFailureDelay):
	case <-k.ctx.Done():
	}
	return nil, errors.New("login incorrect")
}

// globalRequests refuses every connection-level request; forwarding attempts are audited.
func (k *sshConn) globalRequests(in <-chan *ssh.Request) {
	for r := range in {
		switch r.Type {
		case "tcpip-forward", "cancel-tcpip-forward", "streamlocal-forward@openssh.com":
			k.refuse("command", r.Type, "not-permitted", nil)
		}
		if r.WantReply {
			r.Reply(false, nil)
		}
	}
}

// session serves one session channel: exactly one scp exec in SCP mode, or the sftp subsystem in
// SFTP mode. Everything else is refused. Requests are drained until the channel closes, because an
// unread request queue would stall the whole connection.
func (k *sshConn) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	run := make(chan func() uint32, 1)
	var drain sync.WaitGroup
	drain.Add(1)
	go func() {
		defer drain.Done()
		claimed := false
		for req := range reqs {
			if claimed {
				req.Reply(false, nil)
				continue
			}
			ok, final, cmd := k.request(ch, req)
			req.Reply(ok, nil)
			if final {
				claimed = true
				run <- cmd
			}
		}
		if !claimed {
			close(run)
		}
	}()
	if cmd := <-run; cmd != nil {
		status := cmd()
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
	}
	ch.Close()
	drain.Wait()
}

// request decides one channel request. final reports that the channel's one command was chosen or
// refused; cmd is nil when refused.
func (k *sshConn) request(ch ssh.Channel, req *ssh.Request) (ok, final bool, cmd func() uint32) {
	p := k.s.config.Protocol
	switch req.Type {
	case "env", "window-change", "signal", "break", "keepalive@openssh.com":
		return false, false, nil
	case "exec":
		line, valid := sshString(req.Payload)
		if !valid {
			return false, true, nil
		}
		if p == SCP && isSCPCommand(line) {
			c, e := parseSCPCommand(line)
			if e != nil {
				// Answer through the scp protocol so the technician sees why, not only "exec failed".
				k.refuse("command", printable(line, 200), "not-permitted", map[string]string{"detail": e.Error()})
				return true, true, func() uint32 { scpError(ch, 2, e.Error()); return 1 }
			}
			return true, true, func() uint32 { return k.scp(ch, c) }
		}
		k.refuse("command", printable(line, 200), "not-permitted", nil)
		return false, true, nil
	case "subsystem":
		name, valid := sshString(req.Payload)
		if valid && p == SFTP && name == "sftp" {
			return true, true, func() uint32 { return k.sftp(ch) }
		}
		k.refuse("command", "subsystem "+printable(name, 64), "not-permitted", nil)
		return false, true, nil
	case "shell":
		k.refuse("command", "shell", "not-permitted", nil)
		return false, true, nil
	case "pty-req", "x11-req", "auth-agent-req@openssh.com":
		k.refuse("command", req.Type, "not-permitted", nil)
		return false, false, nil
	}
	return false, false, nil
}

// sshString reads an SSH string that must fill the whole payload (RFC 4251 section 5).
func sshString(b []byte) (string, bool) {
	if len(b) < 4 || uint64(binary.BigEndian.Uint32(b)) != uint64(len(b)-4) {
		return "", false
	}
	return string(b[4:]), true
}

// printable makes client text safe for an audit record and bounds its length.
func printable(s string, max int) string {
	if len(s) > max {
		s = s[:max]
	}
	return ftpwire.Printable(s)
}

// virtualPath turns a client path into a served path ("" is the root). Paths are relative to the
// root, a leading "/" names the root, and ".." can never climb above it; the result still passes
// the name policy and os.Root. It follows ftpConn.resolve for a client with no working folder.
func virtualPath(arg string) (string, error) {
	arg = strings.ReplaceAll(arg, "\\", "/")
	parts := []string{}
	for _, p := range strings.Split(arg, "/") {
		switch p {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", errors.New("outside-root")
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, p)
		}
	}
	p := strings.Join(parts, "/")
	if p == "" {
		return "", nil
	}
	return store.Name(p)
}

// openServed opens a served file for download by its client path, applying the name policy and
// remapping like FTP RETR. It returns the served name, the mapped name and an audit reason on failure.
func (k *sshConn) openServed(arg string) (name, mapped string, f *os.File, reason string) {
	name, e := virtualPath(arg)
	if e != nil {
		return "", "", nil, "name-policy"
	}
	if name == "" {
		return name, "", nil, "is-a-folder"
	}
	if mapped, e = k.s.resolve(name); e != nil {
		return name, "", nil, "name-policy"
	}
	if f, e = k.s.store.ReadContext(k.ctx, mapped); e != nil {
		switch v, se := k.s.store.Stat(mapped); {
		case se == nil && v.Dir:
			return name, mapped, nil, "is-a-folder"
		case errors.Is(e, os.ErrNotExist):
			return name, mapped, nil, "not-found"
		}
		return name, mapped, nil, "access-denied"
	}
	return name, mapped, f, ""
}

// uploadOutcome sets a write record's result after a failed upload, like ftpConn.done.
func (k *sshConn) uploadOutcome(r *audit.Record, e error) string {
	switch {
	case k.ctx.Err() != nil:
		r.Result, r.Reason = "aborted", "session-ended"
		return "the session ended"
	case errors.Is(e, store.ErrTooLarge):
		r.Result, r.Reason = "refused", "too-large"
		return "upload exceeds the size limit"
	case errors.Is(e, store.ErrSpace):
		r.Result, r.Reason = "refused", "disk-space-floor"
		return "not enough free space in the drop box"
	}
	r.Result, r.Reason = "aborted", "transfer-failed"
	return "transfer failed"
}

// stored copies a drop box receipt into a write record, like ftpConn.stor.
func stored(r *audit.Record, receipt store.Receipt) {
	r.StoredAs = receipt.StoredAs
	r.Findings = receipt.Scan.Codes()
	r.FindingsTruncated = receipt.Scan.Truncated
	r.ChangedSince = receipt.ChangedSince
	r.Changed = receipt.Changed
}
