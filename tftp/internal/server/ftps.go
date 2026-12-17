package server

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
)

// FTPS mode (T12, design section 19) is explicit FTPS from RFC 4217 on the FTP engine. TLS is required,
// not offered: the control connection must switch to TLS before USER, and every data connection must
// run over TLS (PROT P) before a listing or transfer. CCC, which would drop back to cleartext, is
// refused. Implicit FTPS (a TLS-only port, usually 990) is not offered.

var (
	errUnprotected = errors.New("data connection not protected")
	errNotResumed  = errors.New("data connection did not resume the control connection's TLS session")
)

const ftpsHandshake = 30 * time.Second

func (f *ftpConn) ftps() bool { return f.s.config.Protocol == FTPS }

// security runs AUTH, PBSZ, PROT, CCC and the RFC 2228 commands this server does not offer.
func (f *ftpConn) security(c ftpwire.Command) bool {
	ok := func(code int, text string) bool { return f.reply(code, text) == nil }
	switch c.Verb {
	case "AUTH":
		if f.secured {
			return ok(503, "TLS is already active.")
		}
		if m := strings.ToUpper(c.Arg); m != "TLS" && m != "TLS-C" {
			return ok(504, "Only AUTH TLS is supported.")
		}
		// Bytes a client pipelines after AUTH arrive before the handshake and are not protected; a
		// connection that sends them is refused rather than trusted (the STARTTLS command injection
		// class of attack).
		if f.r.Buffered() > 0 {
			f.reply(503, "Commands sent before the TLS handshake are refused.")
			return false
		}
		if f.reply(234, "Starting TLS.") != nil {
			return false
		}
		// Each control connection gets its own session ticket key, and a data connection must resume a
		// session issued on it (as vsftpd's require_ssl_reuse does). Another host behind the same
		// address that races for the passive port cannot complete that, so it never receives a file or
		// supplies an upload. A session started with AllowNoTLSReuse gives up that protection (see stream).
		cfg := f.s.tlsConfig.Clone()
		var key [32]byte
		if _, e := rand.Read(key[:]); e != nil {
			return false
		}
		cfg.SetSessionTicketKeys([][32]byte{key})
		f.tls = cfg
		t := tls.Server(f.conn, cfg)
		t.SetDeadline(time.Now().Add(ftpsHandshake))
		if e := t.HandshakeContext(f.ctx); e != nil {
			r := f.base("login", "")
			r.Reason = "tls-handshake-failed"
			f.finish(&r, f.started)
			return false
		}
		t.SetDeadline(time.Time{})
		f.mu.Lock()
		f.conn = t
		f.mu.Unlock()
		f.r = bufio.NewReaderSize(t, ftpwire.MaxLine)
		f.secured = true
		return true
	case "PBSZ":
		if !f.secured {
			return ok(503, "Send AUTH TLS first.")
		}
		f.pbsz = true
		return ok(200, "PBSZ=0")
	case "PROT":
		switch {
		case !f.secured:
			return ok(503, "Send AUTH TLS first.")
		case !f.pbsz:
			return ok(503, "Send PBSZ 0 first.")
		}
		switch strings.ToUpper(c.Arg) {
		case "P":
			f.protected = true
			return ok(200, "Data connections will use TLS.")
		case "C":
			return ok(536, "Cleartext data connections are not permitted.")
		}
		return ok(504, "Only PROT P is supported.")
	case "CCC":
		r := f.base("command", c.Verb)
		r.Reason = "not-permitted"
		f.finish(&r, time.Now())
		return ok(534, "The control connection stays encrypted.")
	}
	return ok(502, "Command not implemented.")
}

// stream returns the data connection a transfer uses: the connection itself in FTP mode, or a TLS
// server connection over it in FTPS mode. The handshake runs after the 150 reply, when clients start it.
// A data connection must resume the control connection's TLS session unless the session was started
// with AllowNoTLSReuse; one accepted without it is marked in the transfer's audit record.
func (f *ftpConn) stream(data net.Conn, r *audit.Record) (io.ReadWriteCloser, error) {
	if !f.ftps() {
		return data, nil
	}
	t := tls.Server(data, f.tls)
	if e := t.HandshakeContext(f.ctx); e != nil {
		data.Close()
		return nil, e
	}
	if !t.ConnectionState().DidResume {
		if !f.s.config.AllowNoTLSReuse {
			t.Close()
			return nil, errNotResumed
		}
		r.Options["tls_resumed"] = "no"
	}
	return t, nil
}

// dataRefused answers a transfer whose data connection could not open.
func (f *ftpConn) dataRefused(r *audit.Record, e error) bool {
	if errors.Is(e, errUnprotected) {
		r.Reason = "data-unprotected"
		return f.reply(521, "Data connections must be protected: send PBSZ 0 and PROT P.") == nil
	}
	r.Reason = "data-connection-failed"
	return f.reply(425, "Cannot open a data connection.") == nil
}

// tlsFailure names why a data connection's TLS failed, for the audit record.
func tlsFailure(e error) string {
	if errors.Is(e, errNotResumed) {
		return "tls-session-not-resumed"
	}
	return "tls-handshake-failed"
}
