package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
	"github.com/zerotrustgarage/tools/tftp/internal/policy"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

// Protocols a session can serve. One session serves one protocol on its listeners.
const (
	TFTP = "tftp"
	FTP  = "ftp"
)

// Banner states the protocol's limits before a client can send anything (design section 16).
const FTPBanner = "ZTG TFTP in FTP mode. Cleartext: the password and files are not encrypted. Never use for CUI."

// FTP limits (design section 16). Control and data connections are cut when the session ends.
const (
	ftpLoginWindow = 60 * time.Second
	ftpIdle        = 5 * time.Minute
	ftpDataAccept  = 30 * time.Second
	ftpDataIdle    = 60 * time.Second
	ftpMaxFailures = 3
)

// ftpFailureDelay slows each failed login; tests shorten it.
var ftpFailureDelay = time.Second

// credentialAlphabet leaves out characters that are easy to misread on a screen (0 O 1 l I).
const credentialAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"

// Credentials returns a one-time user name and a 20-character password (about 116 bits) for an
// FTP session. They live only in memory and stop working when the session ends.
func Credentials() (user, password string) {
	pick := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = credentialAlphabet[randomIndex(len(credentialAlphabet))]
		}
		return string(b)
	}
	return "ztg-" + strings.ToLower(pick(6)), pick(20)
}

// randomIndex draws without modulo bias from crypto/rand.
func randomIndex(n int) int {
	limit := 256 - 256%n
	var b [1]byte
	for {
		if _, e := rand.Read(b[:]); e != nil {
			panic(e)
		}
		if int(b[0]) < limit {
			return int(b[0]) % n
		}
	}
}

func (s *Server) validateFTP(service bool) error {
	c := s.config
	switch {
	case service:
		return errors.New("FTP mode is interactive only: its one-time credentials are never stored")
	case !c.AcceptCleartext:
		return errors.New("FTP sends the password and files in cleartext: accept that risk to start an FTP session")
	case c.User == "" || len(c.Password) < 16:
		return errors.New("FTP mode requires one-time credentials")
	case c.SinglePort || len(c.Remap) > 0 || len(c.Templates) > 0:
		return errors.New("single-port, remap and template options apply to TFTP only")
	case c.PassiveMin != 0 || c.PassiveMax != 0:
		if c.PassiveMin < 1024 || c.PassiveMax > 65535 || c.PassiveMin > c.PassiveMax {
			return errors.New("passive ports must be a range within 1024..65535")
		}
	}
	return nil
}

func (s *Server) listenFTP(addrs []netip.Addr) error {
	for _, a := range addrs {
		ln, e := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, uint16(s.config.Port))))
		if e != nil {
			for _, l := range s.tcp {
				l.Close()
			}
			s.tcp = nil
			return e
		}
		s.tcp = append(s.tcp, ln)
	}
	return nil
}

func (s *Server) acceptFTP(ctx context.Context, ln *net.TCPListener) {
	defer s.wg.Done()
	for {
		c, e := ln.AcceptTCP()
		if e != nil {
			if ctx.Err() == nil {
				s.mu.Lock()
				if s.err == nil {
					s.err = e
				}
				s.mu.Unlock()
				s.cancel()
			}
			return
		}
		peer := c.RemoteAddr().(*net.TCPAddr).AddrPort()
		local := c.LocalAddr().String()
		if !policy.Allowed(peer.Addr(), s.config.Allow) {
			// Principle 3: no banner and no reply outside the allowlist.
			c.Close()
			s.refuseFTP(audit.Record{Op: "connect", Source: peer.String(), Local: local}, "outside-allowlist")
			continue
		}
		if reason := s.guard.Acquire(peer.Addr().Unmap(), time.Now()); reason != "" {
			c.SetWriteDeadline(time.Now().Add(time.Second))
			io.WriteString(c, ftpwire.Reply(421, "Too many connections; try again later."))
			c.Close()
			s.refuseFTP(audit.Record{Op: "connect", Source: peer.String(), Local: local}, reason)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.guard.Release(peer.Addr().Unmap())
			f := &ftpConn{s: s, ctx: ctx, conn: c, peer: peer, local: c.LocalAddr().(*net.TCPAddr).AddrPort(), started: time.Now()}
			stop := context.AfterFunc(ctx, func() {
				c.SetWriteDeadline(time.Now().Add(time.Second))
				io.WriteString(c, ftpwire.Reply(421, "Session ended."))
				c.Close()
			})
			defer stop()
			defer c.Close()
			f.serve()
		}()
	}
}

// refuseFTP writes a refusal, rate limited per source like TFTP refusals.
func (s *Server) refuseFTP(r audit.Record, reason string) {
	src, _ := netip.ParseAddrPort(r.Source)
	ok, n := s.guard.Audit(src.Addr().Unmap(), time.Now())
	if !ok {
		return
	}
	r.Session, r.Result, r.Reason, r.Suppressed = s.id, "refused", reason, n
	if r.Transfer == "" {
		r.Transfer = ID()
	}
	s.record(r)
}

type ftpConn struct {
	s           *Server
	ctx         context.Context
	conn        *net.TCPConn
	r           *bufio.Reader
	peer, local netip.AddrPort
	started     time.Time
	user        string
	authed      bool
	failures    int
	cwd         string
	ascii       bool
	epsvAll     bool
	pasv        *net.TCPListener
	active      netip.AddrPort
}

func (f *ftpConn) reply(code int, text string) error {
	f.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, e := io.WriteString(f.conn, ftpwire.Reply(code, text))
	return e
}

func (f *ftpConn) base(op, name string) audit.Record {
	return audit.Record{Session: f.s.id, Transfer: ID(), Op: op, Source: f.peer.String(), Local: f.local.String(), Name: name, Result: "refused"}
}

// finish writes a transfer record. Refusals that moved no data share the per-source refusal limit;
// one that ends a transfer midway is always written, so the app never keeps a stale active row.
func (f *ftpConn) finish(r *audit.Record, started time.Time) {
	r.DurationMS = time.Since(started).Milliseconds()
	if r.Result == "refused" && r.Bytes == 0 {
		ok, n := f.s.guard.Audit(f.peer.Addr().Unmap(), time.Now())
		if !ok {
			return
		}
		r.Suppressed = n
	}
	f.s.record(*r)
}

func (f *ftpConn) serve() {
	defer f.closeData()
	f.r = bufio.NewReaderSize(f.conn, ftpwire.MaxLine)
	if f.reply(220, FTPBanner) != nil {
		return
	}
	for f.ctx.Err() == nil {
		deadline := time.Now().Add(ftpIdle)
		if !f.authed {
			deadline = f.started.Add(ftpLoginWindow)
		}
		f.conn.SetReadDeadline(deadline)
		line, e := f.r.ReadSlice('\n')
		if errors.Is(e, bufio.ErrBufferFull) {
			f.reply(500, "Line too long.")
			return
		}
		if e != nil {
			if !f.authed && f.ctx.Err() == nil && errors.Is(e, os.ErrDeadlineExceeded) {
				f.reply(421, "Login time expired.")
			} else if f.authed && errors.Is(e, os.ErrDeadlineExceeded) {
				f.reply(421, "Idle timeout.")
			}
			return
		}
		line = line[:len(line)-1]
		if n := len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
		cmd, e := ftpwire.Parse(line)
		if e != nil {
			if f.reply(500, "Syntax error.") != nil {
				return
			}
			continue
		}
		if !f.handle(cmd) {
			return
		}
	}
}

// handle runs one command and reports whether the control connection stays open.
func (f *ftpConn) handle(c ftpwire.Command) bool {
	ok := func(code int, text string) bool { return f.reply(code, text) == nil }
	switch c.Verb {
	case "QUIT":
		f.reply(221, "Goodbye.")
		return false
	case "NOOP":
		return ok(200, "OK.")
	case "SYST":
		return ok(215, "UNIX Type: L8")
	case "FEAT":
		f.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_, e := io.WriteString(f.conn, "211-Features:\r\n EPRT\r\n EPSV\r\n MDTM\r\n PASV\r\n SIZE\r\n UTF8\r\n211 End\r\n")
		return e == nil
	case "OPTS":
		if strings.EqualFold(c.Arg, "UTF8 ON") {
			return ok(200, "UTF-8 is always on.")
		}
		return ok(501, "Option not supported.")
	case "HELP":
		return ok(214, "See RFC 959. Uploads go to a private drop box; nothing is changed or deleted.")
	case "AUTH", "PBSZ", "PROT", "CCC", "ADAT", "MIC", "CONF", "ENC":
		return ok(502, "FTPS is not offered: this server is cleartext.")
	case "USER":
		if f.authed {
			return ok(503, "Already logged in.")
		}
		f.user = c.Arg
		return ok(331, "Password required.")
	case "PASS":
		return f.login(c.Arg)
	}
	if !f.authed {
		return ok(530, "Log in with USER and PASS first.")
	}
	switch c.Verb {
	case "PWD", "XPWD":
		return ok(257, ftpwire.Quote("/"+f.cwd)+" is the current folder.")
	case "CWD", "XCWD", "CDUP", "XCUP":
		arg := c.Arg
		if c.Verb == "CDUP" || c.Verb == "XCUP" {
			arg = ".."
		}
		p, e := f.resolve(arg)
		if e == nil {
			var v store.Entry
			if v, e = f.s.store.Stat(p); e == nil && !v.Dir {
				e = errors.New("not a folder")
			}
		}
		if e != nil {
			return ok(550, "No such folder.")
		}
		f.cwd = p
		return ok(250, "Folder changed.")
	case "TYPE":
		switch strings.ToUpper(c.Arg) {
		case "I", "L 8":
			f.ascii = false
			return ok(200, "Type set to I.")
		case "A", "A N":
			f.ascii = true
			return ok(200, "Type set to A; files are sent unchanged.")
		}
		return ok(504, "Type not supported.")
	case "MODE":
		if strings.EqualFold(c.Arg, "S") {
			return ok(200, "Mode set to S.")
		}
		return ok(504, "Only stream mode is supported.")
	case "STRU":
		if strings.EqualFold(c.Arg, "F") {
			return ok(200, "Structure set to F.")
		}
		return ok(504, "Only file structure is supported.")
	case "ALLO":
		return ok(202, "No storage allocation needed.")
	case "REST":
		if c.Arg == "0" {
			return ok(350, "Restarting at 0.")
		}
		return ok(504, "Resuming transfers is not supported.")
	case "ABOR":
		return ok(226, "No transfer in progress.")
	case "STAT":
		if c.Arg != "" {
			return ok(504, "Use LIST.")
		}
		return ok(211, fmt.Sprintf("Logged in as %s; session ends %s.", f.user, f.s.Deadline().UTC().Format(time.RFC3339)))
	case "SIZE", "MDTM":
		p, e := f.resolve(c.Arg)
		var v store.Entry
		if e == nil {
			v, e = f.s.store.Stat(p)
		}
		if e != nil || v.Dir {
			return ok(550, "No such file.")
		}
		if c.Verb == "SIZE" {
			return ok(213, fmt.Sprint(v.Size))
		}
		return ok(213, ftpwire.MDTM(v.ModTime))
	case "PASV", "EPSV":
		return f.passive(c)
	case "PORT", "EPRT":
		return f.port(c)
	case "LPRT", "LPSV", "MLSD", "MLST":
		return ok(502, "Command not implemented.")
	case "RETR":
		return f.retr(c.Arg)
	case "STOR":
		return f.stor(c.Arg)
	case "LIST", "NLST":
		return f.list(c)
	case "APPE", "STOU", "DELE", "RMD", "XRMD", "MKD", "XMKD", "RNFR", "RNTO", "SITE":
		r := f.base("command", c.Verb)
		r.Reason = "not-permitted"
		f.finish(&r, time.Now())
		return ok(550, "Not permitted: uploads go to a private drop box and nothing is changed or deleted.")
	}
	return ok(502, "Command not implemented.")
}

func (f *ftpConn) login(password string) bool {
	if f.authed {
		return f.reply(503, "Already logged in.") == nil
	}
	if f.user == "" {
		return f.reply(503, "Send USER first.") == nil
	}
	// Compare fixed-length digests in constant time; neither value is ever logged.
	gotUser, wantUser := sha256.Sum256([]byte(f.user)), sha256.Sum256([]byte(f.s.config.User))
	gotPass, wantPass := sha256.Sum256([]byte(password)), sha256.Sum256([]byte(f.s.config.Password))
	match := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) & subtle.ConstantTimeCompare(gotPass[:], wantPass[:])
	r := f.base("login", "")
	r.Options = map[string]string{"user": ftpwire.Printable(f.user)}
	if match == 1 {
		f.authed = true
		r.Result = "complete"
		f.finish(&r, f.started)
		return f.reply(230, "Logged in. Cleartext session: never transfer CUI.") == nil
	}
	f.failures++
	f.user = ""
	r.Reason = "bad-credentials"
	f.finish(&r, f.started)
	select {
	case <-time.After(ftpFailureDelay):
	case <-f.ctx.Done():
		return false
	}
	if f.failures >= ftpMaxFailures {
		f.reply(421, "Too many failed logins.")
		return false
	}
	return f.reply(530, "Login incorrect.") == nil
}

// resolve turns a client path into a served path ("" is the root). "." and ".." move within the
// virtual tree and can never climb above it; the result still passes the name policy and os.Root.
func (f *ftpConn) resolve(arg string) (string, error) {
	if arg == "" {
		return f.cwd, nil
	}
	arg = strings.ReplaceAll(arg, "\\", "/")
	parts := []string{}
	if !strings.HasPrefix(arg, "/") && f.cwd != "" {
		parts = strings.Split(f.cwd, "/")
	}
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

func (f *ftpConn) closeData() {
	if f.pasv != nil {
		f.pasv.Close()
		f.pasv = nil
	}
	f.active = netip.AddrPort{}
}

func (f *ftpConn) passive(c ftpwire.Command) bool {
	if c.Verb == "EPSV" && strings.EqualFold(c.Arg, "ALL") {
		f.epsvAll = true
		return f.reply(200, "EPSV ALL accepted.") == nil
	}
	is4 := f.local.Addr().Unmap().Is4()
	if c.Verb == "PASV" && !is4 {
		return f.reply(425, "PASV needs IPv4; use EPSV.") == nil
	}
	if c.Verb == "EPSV" && c.Arg != "" && !(c.Arg == "1" && is4 || c.Arg == "2" && !is4) {
		return f.reply(522, "Network protocol not supported; use (1,2).") == nil
	}
	f.closeData()
	local := f.local.Addr()
	if is4 {
		local = local.Unmap()
	}
	ln, e := f.s.listenPassive(local)
	if e != nil {
		return f.reply(425, "Cannot open a data connection.") == nil
	}
	f.pasv = ln
	port := ln.Addr().(*net.TCPAddr).AddrPort().Port()
	if c.Verb == "EPSV" {
		return f.reply(229, strings.TrimPrefix(ftpwire.EPSV(port), "229 ")) == nil
	}
	text, _ := ftpwire.PASV(netip.AddrPortFrom(local, port))
	return f.reply(227, strings.TrimPrefix(text, "227 ")) == nil
}

func (s *Server) listenPassive(a netip.Addr) (*net.TCPListener, error) {
	lo, hi := s.config.PassiveMin, s.config.PassiveMax
	if lo == 0 {
		return net.ListenTCP("tcp", net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, 0)))
	}
	span := hi - lo + 1
	start := mrand.IntN(span)
	var last error
	for i := 0; i < span; i++ {
		ln, e := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, uint16(lo+(start+i)%span))))
		if e == nil {
			return ln, nil
		}
		last = e
	}
	return nil, last
}

// port accepts an active-mode address only for the client's own IP and an unprivileged port
// (RFC 2577 section 3), so the server can never be used to reach a third host.
func (f *ftpConn) port(c ftpwire.Command) bool {
	if f.epsvAll {
		return f.reply(501, "EPSV ALL is in effect.") == nil
	}
	var a netip.AddrPort
	var e error
	if c.Verb == "PORT" {
		a, e = ftpwire.ParsePORT(c.Arg)
	} else {
		a, e = ftpwire.ParseEPRT(c.Arg)
	}
	if e != nil {
		return f.reply(501, "Syntax error in address.") == nil
	}
	if a.Addr().Unmap() != f.peer.Addr().Unmap().WithZone("") || a.Port() < 1024 {
		r := f.base("command", c.Verb)
		r.Reason = "port-refused"
		f.finish(&r, time.Now())
		return f.reply(504, "Active mode is allowed only to your own address and an unprivileged port.") == nil
	}
	f.closeData()
	f.active = netip.AddrPortFrom(f.peer.Addr(), a.Port())
	return f.reply(200, "Active mode address accepted.") == nil
}

// openData connects the data channel; passive connections must come from the control peer's IP.
func (f *ftpConn) openData() (net.Conn, string, error) {
	defer f.closeData()
	if f.pasv != nil {
		ln := f.pasv
		ln.SetDeadline(time.Now().Add(ftpDataAccept))
		for {
			c, e := ln.AcceptTCP()
			if e != nil {
				return nil, "", e
			}
			if c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap().WithZone("") == f.peer.Addr().Unmap().WithZone("") {
				return c, "passive", nil
			}
			c.Close()
		}
	}
	if f.active.IsValid() {
		d := net.Dialer{Timeout: 15 * time.Second, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(f.local.Addr(), 0))}
		c, e := d.DialContext(f.ctx, "tcp", f.active.String())
		return c, "active", e
	}
	return nil, "", errors.New("no data address")
}

// dataConn renews an idle deadline on every read and write, and closes when the session ends.
type dataConn struct {
	net.Conn
	stop func() bool
}

func newDataConn(ctx context.Context, c net.Conn) *dataConn {
	return &dataConn{Conn: c, stop: context.AfterFunc(ctx, func() { c.Close() })}
}
func (d *dataConn) Read(b []byte) (int, error) {
	d.Conn.SetReadDeadline(time.Now().Add(ftpDataIdle))
	return d.Conn.Read(b)
}
func (d *dataConn) Write(b []byte) (int, error) {
	d.Conn.SetWriteDeadline(time.Now().Add(ftpDataIdle))
	return d.Conn.Write(b)
}
func (d *dataConn) Close() error { d.stop(); return d.Conn.Close() }

func (f *ftpConn) options(mode string) map[string]string {
	t := "I"
	if f.ascii {
		t = "A"
	}
	return map[string]string{"type": t, "data": mode}
}

func (f *ftpConn) retr(arg string) bool {
	started := time.Now()
	r := f.base("read", arg)
	defer f.finish(&r, started)
	name, e := f.resolve(arg)
	if e != nil || name == "" {
		r.Reason = "name-policy"
		return f.reply(550, "Name refused by policy.") == nil
	}
	r.Name = name
	mapped, e := f.s.resolve(name)
	if e != nil {
		r.Reason = "name-policy"
		return f.reply(550, "Name refused by policy.") == nil
	}
	if mapped != name {
		r.MappedName = mapped
	}
	file, e := f.s.store.ReadContext(f.ctx, mapped)
	if e != nil {
		r.Reason = "access-denied"
		if errors.Is(e, os.ErrNotExist) {
			r.Reason = "not-found"
		}
		return f.reply(550, "File unavailable: "+r.Reason+".") == nil
	}
	defer file.Close()
	info, e := file.Stat()
	if e != nil {
		r.Reason = "access-denied"
		return f.reply(550, "File unavailable.") == nil
	}
	conn, mode, e := f.openData()
	if e != nil {
		r.Reason = "data-connection-failed"
		return f.reply(425, "Cannot open a data connection.") == nil
	}
	r.Options = f.options(mode)
	data := newDataConn(f.ctx, conn)
	defer data.Close()
	if f.reply(150, fmt.Sprintf("Sending %s (%d bytes).", name, info.Size())) != nil {
		r.Result, r.Reason = "aborted", "control-connection-lost"
		return false
	}
	h := sha256.New()
	n, e := io.Copy(data, io.TeeReader(f.s.progressReader(file, r), h))
	r.Bytes, r.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	if e == nil {
		e = data.Close()
	}
	return f.done(&r, e, "Transfer complete.")
}

// done sets the outcome after a data transfer and sends the final reply.
func (f *ftpConn) done(r *audit.Record, e error, success string) bool {
	switch {
	case e == nil:
		r.Result = "complete"
		return f.reply(226, success) == nil
	case f.ctx.Err() != nil:
		r.Result, r.Reason = "aborted", "session-ended"
		return false
	case errors.Is(e, store.ErrTooLarge):
		r.Result, r.Reason = "refused", "too-large"
		return f.reply(552, "Upload exceeds the size limit.") == nil
	case errors.Is(e, store.ErrSpace):
		r.Result, r.Reason = "refused", "disk-space-floor"
		return f.reply(452, "Not enough free space in the drop box.") == nil
	case errors.Is(e, os.ErrDeadlineExceeded):
		r.Result = "timeout"
		return f.reply(426, "Data connection timed out.") == nil
	default:
		r.Result, r.Reason = "aborted", "transfer-failed"
		return f.reply(426, "Transfer aborted.") == nil
	}
}

func (f *ftpConn) stor(arg string) bool {
	started := time.Now()
	r := f.base("write", arg)
	defer f.finish(&r, started)
	if f.s.drop == nil {
		r.Reason = "write-disabled"
		return f.reply(550, "Uploads are not enabled for this session.") == nil
	}
	name, e := f.resolve(arg)
	if e != nil || name == "" {
		r.Reason = "name-policy"
		return f.reply(553, "Name refused by policy.") == nil
	}
	r.Name = name
	upload, e := f.s.drop.Begin(f.peer.Addr(), name, -1)
	if e != nil {
		r.Reason = "upload-unavailable"
		code := 550
		if errors.Is(e, store.ErrSpace) {
			r.Reason, code = "disk-space-floor", 452
		}
		return f.reply(code, "Upload unavailable: "+r.Reason+".") == nil
	}
	defer upload.Close()
	conn, mode, e := f.openData()
	if e != nil {
		r.Reason = "data-connection-failed"
		return f.reply(425, "Cannot open a data connection.") == nil
	}
	r.Options = f.options(mode)
	data := newDataConn(f.ctx, conn)
	defer data.Close()
	if f.reply(150, "Ready to receive "+name+" into the private drop box.") != nil {
		r.Result, r.Reason = "aborted", "control-connection-lost"
		return false
	}
	h := sha256.New()
	n, e := copyUpload(f.s.progressWriter(upload, r), h, data)
	r.Bytes, r.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	if e == nil {
		if e = f.ctx.Err(); e == nil {
			var receipt store.Receipt
			if receipt, e = upload.Commit(n, r.SHA256); e == nil {
				r.StoredAs = receipt.StoredAs
				r.Findings = receipt.Scan.Codes()
				r.FindingsTruncated = receipt.Scan.Truncated
				r.ChangedSince = receipt.ChangedSince
				r.Changed = receipt.Changed
			}
		}
	}
	return f.done(&r, e, "Upload stored privately; promote it to serve it.")
}

// copyUpload copies into the drop box and the digest; the digest covers only accepted bytes.
func copyUpload(w io.Writer, h hash.Hash, r io.Reader) (int64, error) {
	var total int64
	buf := make([]byte, 32*1024)
	for {
		n, e := r.Read(buf)
		if n > 0 {
			m, we := w.Write(buf[:n])
			h.Write(buf[:m])
			total += int64(m)
			if we != nil {
				return total, we
			}
		}
		if e == io.EOF {
			return total, nil
		}
		if e != nil {
			return total, e
		}
	}
}

func (f *ftpConn) list(c ftpwire.Command) bool {
	started := time.Now()
	arg := c.Arg
	// Clients often pass ls flags ("LIST -la"); they change nothing here.
	for strings.HasPrefix(arg, "-") {
		_, arg, _ = strings.Cut(arg, " ")
	}
	r := f.base("list", arg)
	defer f.finish(&r, started)
	p, e := f.resolve(arg)
	if e != nil {
		r.Reason = "name-policy"
		return f.reply(550, "Name refused by policy.") == nil
	}
	r.Name = "/" + p
	var entries []store.Entry
	if v, e := f.s.store.Stat(p); e != nil {
		r.Reason = "not-found"
		return f.reply(550, "No such file or folder.") == nil
	} else if v.Dir {
		if entries, e = f.s.store.List(p); e != nil {
			r.Reason = "access-denied"
			return f.reply(550, "Folder unavailable.") == nil
		}
	} else {
		entries = []store.Entry{v}
	}
	conn, mode, e := f.openData()
	if e != nil {
		r.Reason = "data-connection-failed"
		return f.reply(425, "Cannot open a data connection.") == nil
	}
	r.Options = map[string]string{"data": mode}
	data := newDataConn(f.ctx, conn)
	defer data.Close()
	if f.reply(150, "Sending listing.") != nil {
		r.Result, r.Reason = "aborted", "control-connection-lost"
		return false
	}
	var b strings.Builder
	now := time.Now()
	for _, v := range entries {
		if c.Verb == "NLST" {
			b.WriteString(v.Name + "\r\n")
		} else {
			b.WriteString(ftpwire.ListLine(v.Name, v.Dir, v.Size, v.ModTime, now))
		}
	}
	n, e := io.WriteString(data, b.String())
	r.Bytes = int64(n)
	if e == nil {
		e = data.Close()
	}
	return f.done(&r, e, "Listing complete.")
}
