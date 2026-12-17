package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

// HTTPS limits (T8, design section 19). Header and idle limits bound what a client that never signs in
// can hold; the transfer idle limit matches FTP data connections, and there is deliberately no limit on
// a whole transfer, because a firmware image over a slow management link can take a long time.
const (
	httpsHeaderTimeout = 10 * time.Second
	httpsIdleTimeout   = 60 * time.Second
	httpsMaxHeader     = 8 << 10
	httpsTransferIdle  = 60 * time.Second
	httpsMaxFailures   = 10
)

// HTTPSRealm names the session in the Basic challenge.
const HTTPSRealm = "ZTG TFTP"

// httpsLockout holds a session's failed sign-in counts. A session bound to several addresses runs one
// serveHTTPS per listener, and a lockout must cover all of them, so it lives on the Server.
type httpsLockout struct {
	mu       sync.Mutex
	failures map[netip.Addr]int
}

// serveHTTPS serves HTTPS mode (T8, design section 19) on one listener: GET and HEAD from the served
// root, PUT into the drop box, over HTTP/1.1 and TLS only. It returns once every connection it
// accepted has finished, so no handler touches the store after the session closes it.
func (s *Server) serveHTTPS(ctx context.Context, ln *net.TCPListener) {
	defer s.wg.Done()
	wantUser, wantPass := sha256.Sum256([]byte(s.config.User)), sha256.Sum256([]byte(s.config.Password))
	h := &httpsHandler{s: s, ctx: ctx, lockout: s.https, wantUser: wantUser, wantPass: wantPass}

	// Advertise only HTTP/1.1 in ALPN, so a client cannot negotiate HTTP/2 or carry a request meant for
	// another protocol on this certificate. Clone: the session's TLS settings stay as prepared.
	cfg := s.tlsConfig.Clone()
	cfg.NextProtos = []string{"http/1.1"}
	var conns sync.WaitGroup
	srv := &http.Server{
		Handler: h,
		// A non-nil empty map turns HTTP/2 off: the engine supports one protocol version, audited the
		// same way for every request.
		TLSNextProto:                 map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ReadHeaderTimeout:            httpsHeaderTimeout,
		IdleTimeout:                  httpsIdleTimeout,
		MaxHeaderBytes:               httpsMaxHeader,
		DisableGeneralOptionsHandler: true, // "OPTIONS *" reaches the handler and is refused like any other method
		// net/http's own messages would name peers and errors outside the audit log; every outcome that
		// matters is audited instead.
		ErrorLog:    log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(c context.Context, conn net.Conn) context.Context {
			return context.WithValue(c, httpsConnKey{}, &httpsConn{
				peer:    conn.RemoteAddr().(*net.TCPAddr).AddrPort(),
				local:   conn.LocalAddr().(*net.TCPAddr).AddrPort(),
				started: time.Now(),
			})
		},
		// net/http reports StateNew from the Serve goroutine before Serve returns, and StateClosed when a
		// connection's goroutine ends, after its handler. Counting them lets this function wait for
		// handlers that are still running after Close.
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				conns.Add(1)
			case http.StateClosed, http.StateHijacked:
				h.closed(c)
				conns.Done()
			}
		},
	}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	e := srv.Serve(tls.NewListener(&admitListener{s: s, ln: ln}, cfg))
	if ctx.Err() == nil {
		s.fail(e)
	}
	stop()
	srv.Close()
	conns.Wait()
}

// admitListener applies the allowlist and per-source connection limits before TLS starts, so a refused
// source never sees a certificate. Over-limit sources are closed without an HTTP reply: answering would
// mean completing a TLS handshake for them first.
type admitListener struct {
	s  *Server
	ln *net.TCPListener
}

func (l *admitListener) Accept() (net.Conn, error) {
	for {
		c, e := l.ln.AcceptTCP()
		if e != nil {
			return nil, e
		}
		if _, release, ok := l.s.admit(c, nil); ok {
			return &admittedConn{TCPConn: c, release: release}, nil
		}
	}
}
func (l *admitListener) Close() error   { return l.ln.Close() }
func (l *admitListener) Addr() net.Addr { return l.ln.Addr() }

// admittedConn returns its per-source slot once, however many times net/http closes it.
type admittedConn struct {
	*net.TCPConn
	once    sync.Once
	release func()
}

func (c *admittedConn) Close() error {
	c.once.Do(c.release)
	return c.TCPConn.Close()
}

type httpsConnKey struct{}

// httpsConn is per-connection state. net/http serves one request at a time on an HTTP/1.1 connection,
// so it needs no lock.
type httpsConn struct {
	peer, local netip.AddrPort
	started     time.Time
	signedIn    bool
}

func (c *httpsConn) base(s *Server, op, name, method string) audit.Record {
	return audit.Record{Session: s.id, Transfer: ID(), Op: op, Source: c.peer.String(), Local: c.local.String(), Name: name, Result: "refused", Options: map[string]string{"method": ftpwire.Printable(method)}}
}

type httpsHandler struct {
	s                  *Server
	ctx                context.Context
	lockout            *httpsLockout
	wantUser, wantPass [sha256.Size]byte
}

// closed audits a connection that ended without completing a TLS handshake: a client that rejected the
// certificate, offered only refused versions, suites or groups, or spoke plain HTTP. It shares the
// per-source refusal limit, so a scanner cannot fill the log.
func (h *httpsHandler) closed(c net.Conn) {
	t, ok := c.(*tls.Conn)
	if !ok || h.ctx.Err() != nil || t.ConnectionState().HandshakeComplete {
		return
	}
	h.s.refuseTCP(audit.Record{Op: "connect", Source: t.RemoteAddr().String(), Local: t.LocalAddr().String()}, "tls-handshake-failed")
}

// finish writes a request record. Refusals that moved no data share the per-source refusal limit, as
// in FTP mode; a transfer that ends midway is always written.
func (h *httpsHandler) finish(c *httpsConn, r *audit.Record, started time.Time) {
	r.DurationMS = time.Since(started).Milliseconds()
	if r.Result == "refused" && r.Bytes == 0 {
		ok, n := h.s.guard.Audit(c.peer.Addr().Unmap(), time.Now())
		if !ok {
			return
		}
		r.Suppressed = n
	}
	h.s.record(*r)
}

func (h *httpsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := r.Context().Value(httpsConnKey{}).(*httpsConn)
	hd := w.Header()
	hd.Set("X-ZTG-Notice", NotValidated)
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	// net/http keeps a write deadline set during an earlier response on this connection; start each
	// response with a fresh one so a reused connection never inherits an expired deadline.
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(httpsTransferIdle))
	path, ok := h.signIn(w, r, c)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		h.get(w, r, c, path)
	case http.MethodPut:
		h.put(w, r, c, path)
	default:
		rec := c.base(h.s, "command", path, r.Method)
		rec.Reason = "not-permitted"
		h.finish(c, &rec, time.Now())
		hd.Set("Allow", "GET, HEAD, PUT")
		reply(w, http.StatusMethodNotAllowed, "Not permitted: files are read with GET and uploads go to a private drop box with PUT.")
	}
}

func reply(w http.ResponseWriter, code int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, text+"\n")
}

// splitToken separates the first segment of a request path, which may carry the session password for
// device CLIs that take only a URL (https://host/<password>/image.out). Backslashes count as slashes,
// as in every other name the server accepts.
func splitToken(p string) (token, rest string, ok bool) {
	p = strings.TrimPrefix(strings.ReplaceAll(p, "\\", "/"), "/")
	token, rest, ok = strings.Cut(p, "/")
	return token, rest, ok && token != ""
}

// signIn checks the one-time credentials on every request, from Basic auth or the path token, and
// returns the path with the token removed. Login success is audited once per connection (a device
// that downloads over a fresh connection each time leaves one login record per download); failures
// are audited every time, without the password, the token or the path that held it.
func (h *httpsHandler) signIn(w http.ResponseWriter, r *http.Request, c *httpsConn) (string, bool) {
	path := r.URL.Path
	token, rest, hasToken := splitToken(path)
	user, pass, basic := r.BasicAuth()
	src := c.peer.Addr().Unmap()

	// Compare fixed-length digests in constant time, under the lock, so the count of failures is exact
	// even when one source signs in over several connections at once.
	l := h.lockout
	l.mu.Lock()
	if _, known := l.failures[src]; !known && len(l.failures) >= httpsMaxLockouts {
		// The table is full: further new sources share one count, so it never grows past the cap.
		src = netip.Addr{}
	}
	if l.failures[src] >= httpsMaxFailures {
		l.mu.Unlock()
		rec := c.base(h.s, "login", "", r.Method)
		rec.Reason = "locked-out"
		h.finish(c, &rec, c.started)
		w.Header().Set("Connection", "close")
		reply(w, http.StatusForbidden, "Too many failed sign-ins from this address; start a new session.")
		return "", false
	}
	gotToken := sha256.Sum256([]byte(token))
	gotUser, gotPass := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
	tokenOK := hasToken && subtle.ConstantTimeCompare(gotToken[:], h.wantPass[:]) == 1
	basicOK := basic && subtle.ConstantTimeCompare(gotUser[:], h.wantUser[:])&subtle.ConstantTimeCompare(gotPass[:], h.wantPass[:]) == 1
	// Without Basic auth, a first path segment counts as a sign-in attempt only when it is shaped like a
	// session password. Browsers, wget and PowerShell send their first request without credentials and
	// add them after the 401; their ordinary paths (/fw/image.bin) must not count toward the lockout.
	attempted := basic || hasToken && tokenShaped(token)
	if !tokenOK && !basicOK && attempted {
		l.failures[src]++
	}
	l.mu.Unlock()

	if tokenOK {
		path = rest
	}
	if tokenOK || basicOK {
		if !c.signedIn {
			c.signedIn = true
			rec := c.base(h.s, "login", "", r.Method)
			rec.Result = "complete"
			if basicOK {
				rec.Options["auth"], rec.Options["user"] = "basic", ftpwire.Printable(user)
			} else {
				rec.Options["auth"] = "url-token"
			}
			if t := r.TLS; t != nil {
				rec.Options["tls"] = tls.VersionName(t.Version)
				rec.Options["cipher"] = tls.CipherSuiteName(t.CipherSuite)
				rec.Options["group"] = t.CurveID.String()
			}
			h.finish(c, &rec, c.started)
		}
		return path, true
	}

	rec := c.base(h.s, "login", "", r.Method)
	if basic {
		rec.Options["user"] = ftpwire.Printable(user)
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="`+HTTPSRealm+`"`)
	if !attempted {
		// A request with no credentials at all is the challenge browsers and some clients need before
		// they send any; it does not count toward the lockout and is not delayed.
		rec.Reason = "no-credentials"
		h.finish(c, &rec, c.started)
		reply(w, http.StatusUnauthorized, "Sign in with the session's one-time credentials.")
		return "", false
	}
	rec.Reason = "bad-credentials"
	h.finish(c, &rec, c.started)
	select {
	case <-time.After(ftpFailureDelay):
	case <-r.Context().Done():
		return "", false
	}
	reply(w, http.StatusUnauthorized, "Sign-in incorrect.")
	return "", false
}

// servedPath turns a request path into a served name ("" is the root). "." and ".." move within the
// virtual tree and can never climb above it; the result still passes the name policy and os.Root.
func servedPath(p string) (string, error) {
	parts := []string{}
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", errors.New("outside-root")
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return store.Name(strings.Join(parts, "/"))
}

// idleWriter and idleReader renew a deadline on every write or read, so a stalled peer is cut after
// httpsTransferIdle while a slow but moving transfer runs as long as the session.
type idleWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (i idleWriter) Write(b []byte) (int, error) {
	i.rc.SetWriteDeadline(time.Now().Add(httpsTransferIdle))
	return i.w.Write(b)
}

type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i idleReader) Read(b []byte) (int, error) {
	i.rc.SetReadDeadline(time.Now().Add(httpsTransferIdle))
	return i.r.Read(b)
}

// get serves GET and HEAD. HEAD is a status query like FTP SIZE: a successful one is not recorded
// beyond the login, while a refused one is, because it may be probing names. There are no listings,
// no ranges (a Range header is ignored and the whole file is sent), no redirects and no cookies.
func (h *httpsHandler) get(w http.ResponseWriter, r *http.Request, c *httpsConn, raw string) {
	started := time.Now()
	head := r.Method == http.MethodHead
	rec := c.base(h.s, "read", raw, r.Method)
	defer func() {
		if !head || rec.Result != "complete" {
			h.finish(c, &rec, started)
		}
	}()
	name, e := servedPath(raw)
	if e != nil {
		rec.Reason = "name-policy"
		reply(w, http.StatusForbidden, "Name refused by policy.")
		return
	}
	if name == "" {
		rec.Name, rec.Reason = "/", "folder"
		reply(w, http.StatusNotFound, "Not found.")
		return
	}
	rec.Name = name
	mapped, e := h.s.resolve(name)
	if e != nil {
		rec.Reason = "name-policy"
		reply(w, http.StatusForbidden, "Name refused by policy.")
		return
	}
	if mapped != name {
		rec.MappedName = mapped
	}
	file, e := h.s.store.ReadContext(r.Context(), mapped)
	if e != nil {
		switch {
		case h.ctx.Err() != nil:
			rec.Result, rec.Reason = "aborted", "session-ended"
			return
		case errors.Is(e, os.ErrNotExist):
			rec.Reason = "not-found"
			reply(w, http.StatusNotFound, "Not found.")
		case isFolder(h.s.store, mapped):
			rec.Reason = "folder"
			reply(w, http.StatusNotFound, "Not found.")
		default:
			// Includes names a manifest does not approve, which are refused whether or not they exist.
			rec.Reason = "access-denied"
			reply(w, http.StatusForbidden, "Access denied.")
		}
		return
	}
	defer file.Close()
	info, e := file.Stat()
	if e != nil {
		rec.Reason = "access-denied"
		reply(w, http.StatusForbidden, "Access denied.")
		return
	}
	size := info.Size()
	hd := w.Header()
	hd.Set("Content-Length", strconv.FormatInt(size, 10))
	hd.Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if head {
		rec.Result = "complete"
		return
	}
	rc := http.NewResponseController(w)
	sum := sha256.New()
	// CopyN never sends more than the Content-Length already declared, even if the file grew; a file
	// that shrank ends the transfer early and is recorded as failed.
	n, e := io.CopyN(idleWriter{w, rc}, io.TeeReader(h.s.progressReader(file, rec), sum), size)
	rec.Bytes, rec.SHA256 = n, hex.EncodeToString(sum.Sum(nil))
	if e == nil {
		e = rc.Flush()
	}
	h.outcome(&rec, e)
}

func isFolder(st *store.Store, name string) bool {
	v, e := st.Stat(name)
	return e == nil && v.Dir
}

// outcome sets the result of a transfer from its error and returns the status to send, if a response
// can still be sent.
func (h *httpsHandler) outcome(rec *audit.Record, e error) (int, string) {
	switch {
	case e == nil:
		rec.Result = "complete"
		return http.StatusCreated, "Upload stored privately; promote it to serve it."
	case h.ctx.Err() != nil:
		rec.Result, rec.Reason = "aborted", "session-ended"
		return http.StatusServiceUnavailable, "Session ended."
	case errors.Is(e, store.ErrTooLarge):
		rec.Result, rec.Reason = "refused", "too-large"
		return http.StatusRequestEntityTooLarge, "Upload exceeds the size limit."
	case errors.Is(e, store.ErrSpace):
		rec.Result, rec.Reason = "refused", "disk-space-floor"
		return http.StatusInsufficientStorage, "Not enough free space in the drop box."
	case errors.Is(e, os.ErrDeadlineExceeded):
		rec.Result = "timeout"
		return http.StatusRequestTimeout, "Transfer timed out."
	default:
		rec.Result, rec.Reason = "aborted", "transfer-failed"
		return http.StatusBadRequest, "Transfer failed."
	}
}

// put stores an upload in the private drop box: never in the served root, never over another file,
// and never served until a person promotes it.
func (h *httpsHandler) put(w http.ResponseWriter, r *http.Request, c *httpsConn, raw string) {
	started := time.Now()
	rec := c.base(h.s, "write", raw, r.Method)
	defer h.finish(c, &rec, started)
	// A refused upload leaves its body unread; closing the connection keeps the rest of it from being
	// parsed as the next request.
	refuse := func(code int, reason, text string) {
		rec.Reason = reason
		w.Header().Set("Connection", "close")
		reply(w, code, text)
	}
	if h.s.drop == nil {
		refuse(http.StatusForbidden, "write-disabled", "Uploads are not enabled for this session.")
		return
	}
	name, e := servedPath(raw)
	if e != nil || name == "" {
		refuse(http.StatusForbidden, "name-policy", "Name refused by policy.")
		return
	}
	rec.Name = name
	// The declared length, when there is one, is checked against the size cap and free space before
	// any byte is read, and the store holds the client to it.
	upload, e := h.s.drop.Begin(c.peer.Addr(), name, r.ContentLength)
	if e != nil {
		switch {
		case errors.Is(e, store.ErrTooLarge):
			refuse(http.StatusRequestEntityTooLarge, "too-large", "Upload exceeds the size limit.")
		case errors.Is(e, store.ErrSpace):
			refuse(http.StatusInsufficientStorage, "disk-space-floor", "Not enough free space in the drop box.")
		default:
			refuse(http.StatusInternalServerError, "upload-unavailable", "Upload unavailable.")
		}
		return
	}
	defer upload.Close()
	sum := sha256.New()
	n, e := copyUpload(h.s.progressWriter(upload, rec), sum, idleReader{r.Body, http.NewResponseController(w)})
	rec.Bytes, rec.SHA256 = n, hex.EncodeToString(sum.Sum(nil))
	if e == nil {
		if e = h.ctx.Err(); e == nil {
			var receipt store.Receipt
			if receipt, e = upload.Commit(n, rec.SHA256); e == nil {
				rec.StoredAs = receipt.StoredAs
				rec.Findings = receipt.Scan.Codes()
				rec.FindingsTruncated = receipt.Scan.Truncated
				rec.ChangedSince = receipt.ChangedSince
				rec.Changed = receipt.Changed
			}
		}
	}
	code, text := h.outcome(&rec, e)
	if e != nil {
		w.Header().Set("Connection", "close")
	}
	reply(w, code, text)
}

// httpsMaxLockouts bounds the per-source failure table, like the guard's own source table.
const httpsMaxLockouts = 4096

// tokenShaped reports whether a path segment could be a session password from Credentials().
func tokenShaped(t string) bool {
	if len(t) != 20 {
		return false
	}
	for i := 0; i < len(t); i++ {
		if !strings.ContainsRune(credentialAlphabet, rune(t[i])) {
			return false
		}
	}
	return true
}
