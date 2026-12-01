package exonprem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
)

// DefaultTimeout bounds one mailbox step when the caller's context has no
// earlier deadline. Microsoft notes a delay of about 40 seconds per write with
// the management tools until the last server is cleaned out of AD.
const DefaultTimeout = 3 * time.Minute

// Remote is the production Mailboxer: it runs EnableRemoteMailboxScript
// through a dirsync.Runner (dirsync.PowerShellRunner on Windows) as the
// signed-in AD account that cred lends.
type Remote struct {
	det    Detection
	server string
	run    dirsync.Runner
	cred   dirsync.CredentialSource

	// DomainController, when set, is passed as -DomainController so Exchange
	// reads and writes the DC where the onboarding job created the user,
	// instead of waiting for replication. Optional.
	DomainController string
	// Timeout bounds each call; DefaultTimeout when zero.
	Timeout time.Duration
	// Now returns the current time; time.Now when nil.
	Now func() time.Time
}

// New returns the Mailboxer for det. server is the Exchange server's DNS name
// for model hybrid-server, or the DNS name of the host with the Exchange
// management tools for model hybrid-tools (it may be the local computer's
// name). The account cred lends needs remote PowerShell access to that host
// and the Exchange rights to run Enable-RemoteMailbox (an RBAC role on an
// Exchange server; domain admin or Recipient Management EMT with the tools).
func New(det Detection, server string, run dirsync.Runner, cred dirsync.CredentialSource) Mailboxer {
	return &Remote{det: det, server: strings.TrimSpace(server), run: run, cred: cred}
}

var _ Mailboxer = (*Remote)(nil)

func (r *Remote) Detection() Detection { return r.det }

func (r *Remote) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// scriptResult is the script's output.
type scriptResult struct {
	DistinguishedName    string `json:"distinguishedName"`
	UserPrincipalName    string `json:"userPrincipalName"`
	RemoteRoutingAddress string `json:"remoteRoutingAddress"`
	PrimarySMTPAddress   string `json:"primarySmtpAddress"`
	RecipientTypeDetails string `json:"recipientTypeDetails"`
	AlreadyEnabled       bool   `json:"alreadyEnabled"`
}

// EnableRemoteMailbox runs Enable-RemoteMailbox for an existing AD user and
// verifies the result with Get-RemoteMailbox. identity is the user's UPN or
// DN; remoteRoutingAddress is an address in the tenant's
// mail.onmicrosoft.com (or mail.onmicrosoft.us) domain. A user who already has
// a remote mailbox with the same routing address succeeds without a change;
// one with a different address is an error. Model cloud-only returns
// ErrNotHybrid.
func (r *Remote) EnableRemoteMailbox(ctx context.Context, identity, remoteRoutingAddress string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	model, err := r.model()
	if err != nil {
		return Result{}, err
	}
	identity, remoteRoutingAddress = strings.TrimSpace(identity), strings.TrimSpace(remoteRoutingAddress)
	if err := ValidateIdentity(identity); err != nil {
		return Result{}, err
	}
	if err := ValidateRemoteRoutingAddress(remoteRoutingAddress); err != nil {
		return Result{}, err
	}
	if err := checkHost(r.server, hostRole(model)); err != nil {
		return Result{}, err
	}
	dc := strings.TrimSpace(r.DomainController)
	if dc != "" {
		if err := checkHost(dc, "domain controller"); err != nil {
			return Result{}, err
		}
	}
	if r.run == nil || r.cred == nil {
		return Result{}, errors.New("Exchange remoting is not available")
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fields := request{server: r.server, model: model, identity: identity, rra: remoteRoutingAddress, dc: dc}
	var out scriptResult
	if err := r.call(ctx, fields, &out); err != nil {
		return Result{}, err
	}
	return r.result(model, identity, remoteRoutingAddress, out)
}

// result checks the script's verification read and builds the Result.
func (r *Remote) result(model Model, identity, want string, out scriptResult) (Result, error) {
	got := routingAddress(out.RemoteRoutingAddress)
	if got == "" {
		return Result{}, fmt.Errorf("%s %s: Get-RemoteMailbox shows no remote routing address for %s", hostRole(model), r.server, identity)
	}
	if !strings.EqualFold(got, want) {
		if out.AlreadyEnabled {
			return Result{}, fmt.Errorf("%w: %s already has a remote mailbox with routing address %s, not %s", ErrConflict, identity, got, want)
		}
		return Result{}, fmt.Errorf("%s %s: after Enable-RemoteMailbox the routing address of %s is %s, not %s", hostRole(model), r.server, identity, got, want)
	}
	msg := "Remote mailbox enabled"
	if out.AlreadyEnabled {
		msg = "Remote mailbox already enabled"
	}
	msg += " on " + r.server
	if model == ModelHybridTools {
		msg += " (Exchange management tools)"
	}
	var detail []string
	if dn := clean(out.DistinguishedName, 300); dn != "" {
		detail = append(detail, dn)
	}
	if p := clean(out.PrimarySMTPAddress, 300); p != "" {
		detail = append(detail, "primary SMTP "+p)
	}
	if t := clean(out.RecipientTypeDetails, 60); t != "" {
		detail = append(detail, t)
	}
	if len(detail) > 0 {
		msg += ": " + strings.Join(detail, "; ")
	}
	return Result{Identity: identity, RemoteRoutingAddress: got, Message: msg, Finished: r.now()}, nil
}

// ErrConflict reports a user whose existing remote mailbox has a different
// routing address; the step does not change it.
var ErrConflict = errors.New("the user already has a different remote mailbox")

func (r *Remote) model() (Model, error) {
	switch r.det.Model {
	case ModelHybridServer, ModelHybridTools:
		return r.det.Model, nil
	case ModelCloudOnly:
		return "", ErrNotHybrid
	case ModelUnknown:
		return "", errors.New("the mailbox model has not been detected; detect it or set it in the settings")
	default:
		return "", fmt.Errorf("unknown mailbox model %q", r.det.Model)
	}
}

func hostRole(m Model) string {
	if m == ModelHybridTools {
		return "Exchange management tools host"
	}
	return "Exchange server"
}

// call runs the script as the signed-in account and decodes its result.
func (r *Remote) call(ctx context.Context, req request, out any) error {
	where := hostRole(req.model) + " " + r.server
	var res []byte
	var runErr error
	err := r.cred.WithCredential(func(c *ad.Credential) error {
		input, err := buildInput(req, c)
		if err != nil {
			return err
		}
		defer wipeBytes(input)
		res, runErr = r.run.Run(ctx, EnableRemoteMailboxScript, input)
		return nil
	})
	if err != nil {
		return err
	}
	if perr := decodeResult(res, out); perr != nil {
		var re *dirsync.RemoteError
		if errors.As(perr, &re) {
			return fmt.Errorf("%s: %w%s", where, perr, hint(req.model, re.Message))
		}
		if runErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("%s: %w", where, ctxErr)
			}
			return fmt.Errorf("%s: %w", where, runErr)
		}
		return fmt.Errorf("%s: %w", where, perr)
	}
	if runErr != nil {
		return fmt.Errorf("%s: %w", where, runErr)
	}
	return nil
}

// hint adds the likely cause to well-known failures.
func hint(m Model, msg string) string {
	l := strings.ToLower(msg)
	switch {
	case strings.Contains(l, "access is denied") || strings.Contains(l, "access denied"):
		if m == ModelHybridTools {
			return " (the signed-in account needs remote PowerShell access to the tools host and membership of Recipient Management EMT)"
		}
		return " (the signed-in account needs remote PowerShell access to Exchange and an Exchange role that allows Enable-RemoteMailbox)"
	case m == ModelHybridTools && (strings.Contains(l, "active directory") && (strings.Contains(l, "unavailable") || strings.Contains(l, "not available") || strings.Contains(l, "could not") || strings.Contains(l, "couldn't"))):
		return " (the remote session on the tools host may be unable to reach a domain controller as the account: Kerberos does not delegate the sign-in to a second hop)"
	}
	return ""
}

// request is the data the script receives besides the credential.
type request struct {
	server, identity, rra, dc string
	model                     Model
}

// buildInput writes the script's JSON input with every non-ASCII character
// escaped, so the console code page cannot alter it. The buffer is sized up
// front so appending never leaves a copy of the password behind; the caller
// wipes the result.
func buildInput(req request, c *ad.Credential) ([]byte, error) {
	if c == nil || strings.TrimSpace(c.User) == "" || len(c.Password) == 0 {
		return nil, errors.New("the signed-in account has no password to use for Exchange")
	}
	if !utf8.Valid(c.Password) {
		return nil, errors.New("the password is not valid UTF-8")
	}
	fields := []struct {
		name  string
		value []byte
	}{
		{"operation", []byte(opEnable)},
		{"server", []byte(req.server)},
		{"model", []byte(req.model)},
		{"user", []byte(c.User)},
		{"domain", []byte(c.Domain)},
		{"password", c.Password},
		{"identity", []byte(req.identity)},
		{"remoteRoutingAddress", []byte(req.rra)},
		{"domainController", []byte(req.dc)},
	}
	size := 2
	for _, f := range fields {
		size += len(f.name) + 6 + 6*len(f.value)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, '{')
	for i, f := range fields {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '"')
		buf = append(buf, f.name...)
		buf = append(buf, '"', ':')
		buf = appendJSONString(buf, f.value)
	}
	buf = append(buf, '}')
	return buf, nil
}

const hexDigits = "0123456789abcdef"

func appendJSONString(buf, s []byte) []byte {
	buf = append(buf, '"')
	for len(s) > 0 {
		r, n := utf8.DecodeRune(s)
		s = s[n:]
		switch {
		case r == '"' || r == '\\':
			buf = append(buf, '\\', byte(r))
		case r >= 0x20 && r < 0x7f:
			buf = append(buf, byte(r))
		default:
			if r >= 0x10000 {
				r1, r2 := utf16.EncodeRune(r)
				buf = appendUnicodeEscape(buf, r1)
				buf = appendUnicodeEscape(buf, r2)
			} else {
				buf = appendUnicodeEscape(buf, r)
			}
		}
	}
	return append(buf, '"')
}

func appendUnicodeEscape(buf []byte, r rune) []byte {
	return append(buf, '\\', 'u', hexDigits[r>>12&0xf], hexDigits[r>>8&0xf], hexDigits[r>>4&0xf], hexDigits[r&0xf])
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// decodeResult finds the last JSON object line in output and decodes it into
// out, or returns the script's error as a *dirsync.RemoteError.
func decodeResult(output []byte, out any) error {
	line := lastJSONLine(output)
	if line == nil {
		return errors.New("no result from the Exchange script")
	}
	var e struct {
		Error *string `json:"error"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return fmt.Errorf("unreadable result from the Exchange script: %w", err)
	}
	if e.Error != nil {
		msg := clean(*e.Error, 1000)
		if msg == "" {
			msg = "the Exchange script failed without a message"
		}
		return &dirsync.RemoteError{Message: msg}
	}
	if err := json.Unmarshal(line, out); err != nil {
		return fmt.Errorf("unreadable result from the Exchange script: %w", err)
	}
	return nil
}

func lastJSONLine(output []byte) []byte {
	lines := bytes.Split(output, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		l := bytes.TrimSpace(lines[i])
		l = bytes.TrimPrefix(l, []byte("\xef\xbb\xbf"))
		if len(l) > 0 && l[0] == '{' {
			return l
		}
	}
	return nil
}

// routingAddress drops the "SMTP:" prefix a ProxyAddress prints with.
func routingAddress(s string) string {
	s = clean(s, 400)
	if len(s) > 5 && strings.EqualFold(s[:5], "smtp:") {
		s = s[5:]
	}
	return s
}

// ValidateIdentity accepts a user principal name (name@dns.domain) or a
// distinguished name (CN=...,DC=...). The value is only ever passed to the
// cmdlet as a parameter value; this check keeps other identity forms, which
// Exchange might resolve ambiguously, out of the step.
func ValidateIdentity(s string) error {
	if s == "" {
		return errors.New("the user identity is empty")
	}
	if len(s) > 2048 || !utf8.ValidString(s) {
		return errors.New("the user identity is too long or not valid text")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return errors.New("the user identity contains a control character")
		}
	}
	if len(s) > 3 && strings.EqualFold(s[:3], "cn=") {
		if !strings.Contains(strings.ToLower(s), ",dc=") || strings.HasSuffix(s, ",") {
			return fmt.Errorf("%q is not a user distinguished name (CN=...,DC=...)", s)
		}
		return nil
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || strings.Count(s, "@") != 1 {
		return fmt.Errorf("%q is not a user principal name or distinguished name", s)
	}
	local, domain := s[:at], s[at+1:]
	if utf8.RuneCountInString(local) > 64 || strings.ContainsAny(local, " \t\"(),:;<>[\\]") {
		return fmt.Errorf("%q is not a valid user principal name", s)
	}
	if !dnsName(domain) || !strings.Contains(domain, ".") {
		return fmt.Errorf("%q is not a valid user principal name (the suffix must be a DNS domain)", s)
	}
	return nil
}

// ValidateRemoteRoutingAddress accepts an SMTP address in the tenant's
// coexistence domain: <tenant>.mail.onmicrosoft.com, or
// <tenant>.mail.onmicrosoft.us for GCC High and DoD.
func ValidateRemoteRoutingAddress(s string) error {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || strings.Count(s, "@") != 1 {
		return fmt.Errorf("%q is not an SMTP address", s)
	}
	local, domain := s[:at], strings.ToLower(s[at+1:])
	if !dotAtom(local) || len(local) > 64 {
		return fmt.Errorf("%q is not a valid SMTP address", s)
	}
	var tenant string
	for _, suffix := range []string{".mail.onmicrosoft.com", ".mail.onmicrosoft.us"} {
		if strings.HasSuffix(domain, suffix) {
			tenant = strings.TrimSuffix(domain, suffix)
		}
	}
	if tenant == "" || strings.Contains(tenant, ".") || !dnsName(tenant) {
		return fmt.Errorf("the remote routing address %q must be in the tenant's mail.onmicrosoft.com (or mail.onmicrosoft.us) domain", s)
	}
	return nil
}

// dotAtom checks an SMTP local part (RFC 5321 Dot-string).
func dotAtom(s string) bool {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(".!#$%&'*+-/=?^_`{|}~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// dnsName checks a DNS host or domain name of letters, digits and hyphens.
func dnsName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-') {
				return false
			}
		}
	}
	return true
}

// checkHost accepts a DNS name only: Kerberos needs the name the host's SPN
// is registered under.
func checkHost(s, role string) error {
	if s == "" {
		return fmt.Errorf("no %s is configured", role)
	}
	if net.ParseIP(s) != nil {
		return fmt.Errorf("use the %s's DNS name, not the address %s (Kerberos needs the name)", role, s)
	}
	if !dnsName(s) {
		return fmt.Errorf("%q is not a valid %s name", s, role)
	}
	return nil
}

// clean trims s, drops control characters and bounds its length, for text
// that came from Exchange or AD.
func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			if r == '\n' || r == '\r' || r == '\t' {
				return ' '
			}
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "..."
	}
	return s
}
