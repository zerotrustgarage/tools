package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/policy"
)

// Encrypted protocols (design section 19). Each serves one session on its own, like FTP mode.
const (
	FTPS  = "ftps"
	HTTPS = "https"
	SCP   = "scp"
	SFTP  = "sftp"
)

// Protocols lists every protocol a session can serve, in the order the app offers them.
var Protocols = []string{TFTP, FTP, FTPS, HTTPS, SCP, SFTP}

// NotValidated must accompany every encrypted mode wherever it is offered: app, CLI, audit and
// documentation (owner decision, December 17, 2026). FIPS mode is about the algorithms and module the
// tool uses; it is not an authorization or an assessment of the tool.
const NotValidated = "ZTG TFTP is not FedRAMP authorized and has not been assessed or validated for CMMC. Its encrypted modes use only FIPS 140-3 approved algorithms, through the Go Cryptographic Module in FIPS 140-3 mode."

// Encrypted reports whether a protocol protects credentials and files in transit.
func Encrypted(p string) bool { return p == FTPS || p == HTTPS || p == SCP || p == SFTP }

// Credentialed reports whether a protocol signs in with one-time session credentials.
func Credentialed(p string) bool { return p != TFTP && p != "" }

// DefaultPort is the well-known port each protocol's clients assume.
func DefaultPort(p string) int {
	switch p {
	case FTP, FTPS:
		return 21
	case HTTPS:
		return 443
	case SCP, SFTP:
		return 22
	}
	return 69
}

// Name is how the app, CLI and audit name a protocol.
func Name(p string) string {
	switch p {
	case FTP:
		return "FTP"
	case FTPS:
		return "FTPS"
	case HTTPS:
		return "HTTPS"
	case SCP:
		return "SCP"
	case SFTP:
		return "SFTP"
	}
	return "TFTP"
}

// label is the text every audit record of a session carries, so an exported line states its protection.
func label(p string) string {
	switch p {
	case FTP:
		return audit.FTP
	case FTPS, HTTPS, SCP, SFTP:
		return Name(p) + ": " + audit.Encrypted
	}
	return audit.TFTP
}

// FIPS reports whether the Go Cryptographic Module runs in FIPS 140-3 mode, and its version.
// Release builds set GOFIPS140 to a CMVP-certified module version; development builds still run in
// FIPS 140-3 mode through the godebug setting in go.mod, with the module in the Go tree.
func FIPS() (bool, string) { return fips140.Enabled(), fips140.Version() }

func validProtocol(p string) bool {
	for _, v := range Protocols {
		if p == v {
			return true
		}
	}
	return false
}

// validateCredentialed checks the start conditions every signed-in protocol shares (design sections 16
// and 19), then the ones particular to each.
func (s *Server) validateCredentialed(service bool) error {
	c := s.config
	n := Name(c.Protocol)
	switch {
	case service:
		return fmt.Errorf("%s mode is interactive only: its one-time credentials are never stored", n)
	case c.Protocol == FTP && !c.AcceptCleartext:
		return errors.New("FTP sends the password and files in cleartext: accept that risk to start an FTP session")
	case c.Protocol != FTP && c.AcceptCleartext:
		return errors.New("cleartext acceptance applies to FTP mode only")
	case c.Protocol != FTPS && c.AllowNoTLSReuse:
		return errors.New("relaxing TLS session reuse applies to FTPS mode only")
	case c.User == "" || len(c.Password) < 16:
		return fmt.Errorf("%s mode requires one-time credentials", n)
	case c.SinglePort || len(c.Remap) > 0 || len(c.Templates) > 0:
		return errors.New("single-port, remap and template options apply to TFTP only")
	case (c.PassiveMin != 0 || c.PassiveMax != 0) && c.Protocol != FTP && c.Protocol != FTPS:
		return errors.New("passive ports apply to FTP and FTPS only")
	case c.PassiveMin != 0 || c.PassiveMax != 0:
		if c.PassiveMin < 1024 || c.PassiveMax > 65535 || c.PassiveMin > c.PassiveMax {
			return errors.New("passive ports must be a range within 1024..65535")
		}
	}
	if (c.CertFile != "" || c.KeyFile != "") && c.Protocol != FTPS && c.Protocol != HTTPS {
		return errors.New("a certificate applies to FTPS and HTTPS only")
	}
	if (c.CertFile == "") != (c.KeyFile == "") {
		return errors.New("give both the certificate and its private key, or neither")
	}
	if Encrypted(c.Protocol) && !fips140.Enabled() {
		return fmt.Errorf("%s mode needs FIPS 140-3 mode; this build runs without it", n)
	}
	return nil
}

// startTCP opens the listeners of a signed-in protocol, prepares its keys, writes the session's first
// audit record and starts accepting. The first record names who started the session, the one-time user
// name (never the password) and, for encrypted modes, the fingerprint and FIPS module version.
func (s *Server) startTCP(ctx context.Context, addrs []netip.Addr) error {
	if e := s.listenTCP(addrs); e != nil {
		return e
	}
	p := s.config.Protocol
	switch p {
	case FTPS, HTTPS:
		if e := s.prepareTLS(addrs); e != nil {
			return e
		}
		s.https = &httpsLockout{failures: map[netip.Addr]int{}}
	case SCP, SFTP:
		if e := s.prepareSSH(); e != nil {
			return e
		}
	}
	r := audit.Record{Session: s.id, Transfer: ID(), Op: "session", Result: "complete", Reason: "cleartext-risk-accepted", Options: map[string]string{"protocol": p, "accepted_by": s.config.AcceptedBy, "user": s.config.User}}
	if Encrypted(p) {
		_, version := FIPS()
		r.Reason = "encrypted-session"
		r.Options["fingerprint"] = s.fingerprint
		r.Options["fips140_module"] = version
	}
	if s.config.AllowNoTLSReuse {
		r.Options["tls_reuse"] = "not-required"
	}
	s.record(r)
	if e := s.log.Err(); e != nil {
		return e
	}
	for _, l := range s.tcp {
		s.wg.Add(1)
		switch p {
		case FTP, FTPS:
			go s.acceptFTP(ctx, l)
		case HTTPS:
			go s.serveHTTPS(ctx, l)
		default:
			go s.acceptSSH(ctx, l)
		}
	}
	return nil
}

// listenTCP opens one TCP listener per bound address.
func (s *Server) listenTCP(addrs []netip.Addr) error {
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

// admit applies principle 3 and the per-source connection limits (section 6) to a new TCP connection
// before the server sends a byte. A source outside the allowlist is closed silently; one over its limit
// gets busy (if not nil) and is closed. Both are audited. When ok, the caller must call release once the
// connection ends.
func (s *Server) admit(c net.Conn, busy func(net.Conn)) (peer netip.AddrPort, release func(), ok bool) {
	peer = c.RemoteAddr().(*net.TCPAddr).AddrPort()
	local := c.LocalAddr().String()
	if !policy.Allowed(peer.Addr(), s.config.Allow) {
		c.Close()
		s.refuseTCP(audit.Record{Op: "connect", Source: peer.String(), Local: local}, "outside-allowlist")
		return peer, nil, false
	}
	if reason := s.guard.Acquire(peer.Addr().Unmap(), time.Now()); reason != "" {
		if busy != nil {
			c.SetWriteDeadline(time.Now().Add(time.Second))
			busy(c)
		}
		c.Close()
		s.refuseTCP(audit.Record{Op: "connect", Source: peer.String(), Local: local}, reason)
		return peer, nil, false
	}
	return peer, func() { s.guard.Release(peer.Addr().Unmap()) }, true
}

// acceptTCP runs an accept loop that admits each connection and hands it to serve on its own goroutine.
// A listener failure while the session is live ends the session with that error.
func (s *Server) acceptTCP(ctx context.Context, ln *net.TCPListener, busy func(net.Conn), serve func(c *net.TCPConn, peer netip.AddrPort)) {
	defer s.wg.Done()
	for {
		c, e := ln.AcceptTCP()
		if e != nil {
			if ctx.Err() == nil {
				s.fail(e)
			}
			return
		}
		peer, release, ok := s.admit(c, busy)
		if !ok {
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer release()
			defer c.Close()
			serve(c, peer)
		}()
	}
}

// fail ends the session with the first error that stopped it.
func (s *Server) fail(e error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = e
	}
	s.mu.Unlock()
	s.cancel()
}

// Fingerprint is the SHA-256 fingerprint of the session's TLS certificate or SSH host key, which the
// technician compares with what the device shows. It is empty for TFTP and FTP.
func (s *Server) Fingerprint() string { return s.fingerprint }

// prepareTLS loads the technician's certificate, or makes one for this session: ECDSA P-256, signed
// with SHA-256, valid only for the bound addresses and until shortly after the session can end.
func (s *Server) prepareTLS(addrs []netip.Addr) error {
	var cert tls.Certificate
	var e error
	if s.config.CertFile != "" {
		if cert, e = tls.LoadX509KeyPair(s.config.CertFile, s.config.KeyFile); e != nil {
			return fmt.Errorf("certificate: %w", e)
		}
		if e = approvedKey(cert.PrivateKey); e != nil {
			return e
		}
	} else if cert, e = sessionCertificate(addrs, s.config.Duration); e != nil {
		return e
	}
	sum := sha256.Sum256(cert.Certificate[0])
	s.fingerprint = ColonHex(sum[:])
	s.tlsConfig = &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		// TLS 1.2 suites limited to ECDHE with AES-GCM; TLS 1.3 suites are AES-GCM in FIPS 140-3 mode.
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		},
		CurvePreferences: []tls.CurveID{tls.CurveP256, tls.CurveP384},
	}
	return nil
}

// approvedKey refuses a technician's key that FIPS 140-3 does not approve for signatures.
func approvedKey(k any) error {
	switch k := k.(type) {
	case *ecdsa.PrivateKey:
		if n := k.Curve.Params().Name; n == "P-256" || n == "P-384" || n == "P-521" {
			return nil
		}
	case *rsa.PrivateKey:
		if k.N.BitLen() >= 2048 {
			return nil
		}
	}
	return errors.New("certificate key must be ECDSA P-256, P-384 or P-521, or RSA of 2048 bits or more")
}

// sessionCertificate makes a self-signed certificate for this session's addresses.
func sessionCertificate(addrs []netip.Addr, d time.Duration) (tls.Certificate, error) {
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return tls.Certificate{}, e
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if e != nil {
		return tls.Certificate{}, e
	}
	if d <= 0 {
		d = 24 * time.Hour
	}
	now := time.Now()
	t := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ZTG TFTP session"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(d + time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, a := range addrs {
		t.IPAddresses = append(t.IPAddresses, net.IP(a.Unmap().AsSlice()))
	}
	der, e := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if e != nil {
		return tls.Certificate{}, e
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// ColonHex formats a digest the way browsers and FortiOS show certificate fingerprints.
func ColonHex(b []byte) string {
	parts := make([]string, len(b))
	for i, v := range b {
		parts[i] = fmt.Sprintf("%02X", v)
	}
	return strings.Join(parts, ":")
}

// writeQuiet is used by engines to say goodbye politely on a connection that is about to close.
func writeQuiet(c net.Conn, text string) {
	c.SetWriteDeadline(time.Now().Add(time.Second))
	io.WriteString(c, text)
}
