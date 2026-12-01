package exonprem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
)

type fakeRunner struct {
	scripts []string
	inputs  []map[string]string
	raw     [][]byte
	out     string
	err     error
}

func (f *fakeRunner) Run(ctx context.Context, script string, input []byte) ([]byte, error) {
	f.scripts = append(f.scripts, script)
	f.raw = append(f.raw, input)
	var m map[string]string
	if err := json.Unmarshal(input, &m); err != nil {
		return nil, err
	}
	f.inputs = append(f.inputs, m)
	return []byte(f.out), f.err
}

type fakeCreds struct{ err error }

func (f *fakeCreds) WithCredential(fn func(*ad.Credential) error) error {
	if f.err != nil {
		return f.err
	}
	c := &ad.Credential{User: "a-alex", Domain: "EXAMPLE", Password: []byte("Pässw\"rd\\1")}
	defer c.Wipe()
	return fn(c)
}

var testNow = time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

const (
	testUPN = "alex.smith@example.com"
	testRRA = "alex.smith@contoso.mail.onmicrosoft.com"
)

func newRemote(model Model, out string) (*Remote, *fakeRunner) {
	r := &fakeRunner{out: out}
	m := New(Detection{Model: model}, "ex01.example.com", r, &fakeCreds{}).(*Remote)
	m.Now = func() time.Time { return testNow }
	return m, r
}

const enabledOut = `WARNING: noisy
{"distinguishedName":"CN=Alex Smith,OU=Staff,DC=example,DC=com","userPrincipalName":"alex.smith@example.com","remoteRoutingAddress":"SMTP:alex.smith@contoso.mail.onmicrosoft.com","primarySmtpAddress":"alex.smith@example.com","recipientTypeDetails":"RemoteUserMailbox","alreadyEnabled":false}
`

func TestEnableRemoteMailboxServer(t *testing.T) {
	m, r := newRemote(ModelHybridServer, enabledOut)
	m.DomainController = "dc01.example.com"
	res, err := m.EnableRemoteMailbox(context.Background(), " "+testUPN+" ", testRRA)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.scripts) != 1 || r.scripts[0] != EnableRemoteMailboxScript {
		t.Fatal("not the fixed script")
	}
	in := r.inputs[0]
	want := map[string]string{"operation": "enable-remote-mailbox", "server": "ex01.example.com", "model": "hybrid-server",
		"user": "a-alex", "domain": "EXAMPLE", "password": "Pässw\"rd\\1", "identity": testUPN,
		"remoteRoutingAddress": testRRA, "domainController": "dc01.example.com"}
	if len(in) != len(want) {
		t.Fatalf("input %v", in)
	}
	for k, v := range want {
		if in[k] != v {
			t.Fatalf("input %s = %q, want %q", k, in[k], v)
		}
	}
	if !bytes.Equal(r.raw[0], make([]byte, len(r.raw[0]))) {
		t.Fatal("input not wiped after the run")
	}
	if bytes.IndexFunc(r.raw[0], func(c rune) bool { return c >= 0x80 }) >= 0 {
		t.Fatal("input is not ASCII")
	}
	if res.Identity != testUPN || res.RemoteRoutingAddress != testRRA || !res.Finished.Equal(testNow) ||
		!strings.HasPrefix(res.Message, "Remote mailbox enabled on ex01.example.com") || !strings.Contains(res.Message, "RemoteUserMailbox") {
		t.Fatalf("result %+v", res)
	}
}

func TestEnableRemoteMailboxTools(t *testing.T) {
	out := strings.Replace(enabledOut, `"alreadyEnabled":false`, `"alreadyEnabled":true`, 1)
	m, r := newRemote(ModelHybridTools, out)
	res, err := m.EnableRemoteMailbox(context.Background(), "CN=Alex Smith,OU=Staff,DC=example,DC=com", strings.ToUpper(testRRA))
	if err != nil {
		t.Fatal(err)
	}
	if r.inputs[0]["model"] != "hybrid-tools" || r.inputs[0]["domainController"] != "" {
		t.Fatalf("input %v", r.inputs[0])
	}
	if !strings.HasPrefix(res.Message, "Remote mailbox already enabled on ex01.example.com (Exchange management tools)") {
		t.Fatalf("message %q", res.Message)
	}
}

func TestEnableRemoteMailboxVerification(t *testing.T) {
	other := strings.Replace(enabledOut, "SMTP:alex.smith@contoso", "SMTP:asmith@contoso", 1)
	m, _ := newRemote(ModelHybridServer, other)
	if _, err := m.EnableRemoteMailbox(context.Background(), testUPN, testRRA); err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("mismatch after enable: %v", err)
	}
	m, _ = newRemote(ModelHybridServer, strings.Replace(other, `"alreadyEnabled":false`, `"alreadyEnabled":true`, 1))
	if _, err := m.EnableRemoteMailbox(context.Background(), testUPN, testRRA); !errors.Is(err, ErrConflict) {
		t.Fatalf("existing mailbox with another address: %v", err)
	}
	m, _ = newRemote(ModelHybridServer, `{"distinguishedName":"CN=x","remoteRoutingAddress":"","alreadyEnabled":false}`)
	if _, err := m.EnableRemoteMailbox(context.Background(), testUPN, testRRA); err == nil {
		t.Fatal("empty routing address accepted")
	}
}

func TestEnableRemoteMailboxErrors(t *testing.T) {
	ctx := context.Background()
	m, r := newRemote(ModelCloudOnly, enabledOut)
	if _, err := m.EnableRemoteMailbox(ctx, testUPN, testRRA); !errors.Is(err, ErrNotHybrid) {
		t.Fatalf("cloud-only: %v", err)
	}
	m, _ = newRemote(ModelUnknown, enabledOut)
	if _, err := m.EnableRemoteMailbox(ctx, testUPN, testRRA); err == nil || errors.Is(err, ErrNotHybrid) {
		t.Fatalf("unknown model: %v", err)
	}
	if len(r.scripts) != 0 {
		t.Fatal("script ran for a model without a step")
	}

	// The script's {"error":...} is a RemoteError, with a hint for access denied.
	m, r = newRemote(ModelHybridTools, `{"error":"Connecting to remote server tools01 failed: Access is denied."}`)
	r.err = errors.New("PowerShell exited with code 1")
	_, err := m.EnableRemoteMailbox(ctx, testUPN, testRRA)
	var re *dirsync.RemoteError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "Recipient Management EMT") || !strings.Contains(err.Error(), "ex01.example.com") {
		t.Fatalf("remote error: %v", err)
	}

	// A runner failure without a result is returned as is.
	m, r = newRemote(ModelHybridServer, "")
	r.err = errors.New("start PowerShell: not found")
	if _, err := m.EnableRemoteMailbox(ctx, testUPN, testRRA); err == nil || !strings.Contains(err.Error(), "start PowerShell") {
		t.Fatalf("runner error: %v", err)
	}
	m, _ = newRemote(ModelHybridServer, "not json at all")
	if _, err := m.EnableRemoteMailbox(ctx, testUPN, testRRA); err == nil || !strings.Contains(err.Error(), "no result") {
		t.Fatalf("no result: %v", err)
	}

	// Credential refusal (a locked session) stops before the runner.
	locked := errors.New("locked")
	r = &fakeRunner{out: enabledOut}
	m2 := New(Detection{Model: ModelHybridServer}, "ex01.example.com", r, &fakeCreds{err: locked})
	if _, err := m2.EnableRemoteMailbox(ctx, testUPN, testRRA); !errors.Is(err, locked) || len(r.scripts) != 0 {
		t.Fatalf("locked: %v", err)
	}

	// Bad configuration and input never reach the runner.
	for _, tc := range []struct{ server, dc, id, rra string }{
		{"", "", testUPN, testRRA},
		{"10.0.0.5", "", testUPN, testRRA},
		{"ex01.example.com; calc", "", testUPN, testRRA},
		{"ex01.example.com", "dc01 example", testUPN, testRRA},
		{"ex01.example.com", "", "alex", testRRA},
		{"ex01.example.com", "", testUPN, "alex@contoso.onmicrosoft.com"},
	} {
		r := &fakeRunner{out: enabledOut}
		m := New(Detection{Model: ModelHybridServer}, tc.server, r, &fakeCreds{}).(*Remote)
		m.DomainController = tc.dc
		if _, err := m.EnableRemoteMailbox(ctx, tc.id, tc.rra); err == nil || len(r.scripts) != 0 {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	m3 := New(Detection{Model: ModelHybridServer}, "ex01.example.com", nil, nil)
	if _, err := m3.EnableRemoteMailbox(ctx, testUPN, testRRA); err == nil {
		t.Fatal("no runner accepted")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m3.EnableRemoteMailbox(cctx, testUPN, testRRA); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestValidateIdentity(t *testing.T) {
	for _, ok := range []string{testUPN, "o'brien@corp.example.com", "zoë@example.com",
		"CN=Smith\\, Alex,OU=Staff,DC=example,DC=com", "cn=alex,dc=example,dc=com"} {
		if err := ValidateIdentity(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "alex", "EXAMPLE\\alex", "alex@", "@example.com", "a@b@example.com", "alex@localhost",
		"alex smith@example.com", "alex@exa_mple.com", "CN=Alex,OU=Staff", "CN=Alex,DC=example,", "alex\n@example.com",
		"x;Remove-Item@example.com", strings.Repeat("a", 65) + "@example.com"} {
		if err := ValidateIdentity(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateRemoteRoutingAddress(t *testing.T) {
	for _, ok := range []string{testRRA, "Alex.Smith@Contoso.MAIL.onmicrosoft.com", "alex+x@contoso-gov.mail.onmicrosoft.us"} {
		if err := ValidateRemoteRoutingAddress(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "alex", "SMTP:" + testRRA, "alex@contoso.onmicrosoft.com", "alex@example.com",
		"alex@mail.onmicrosoft.com", "alex@a.b.mail.onmicrosoft.com", "alex@contoso.mail.onmicrosoft.com.evil.com",
		"al ex@contoso.mail.onmicrosoft.com", ".alex@contoso.mail.onmicrosoft.com", "a..b@contoso.mail.onmicrosoft.com",
		"zoë@contoso.mail.onmicrosoft.com", "a@b@contoso.mail.onmicrosoft.com"} {
		if err := ValidateRemoteRoutingAddress(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBuildInputEscapes(t *testing.T) {
	c := &ad.Credential{User: "Zoë", Password: []byte("p\"w\\😀\x01")}
	b, err := buildInput(request{server: "ex01.example.com", model: ModelHybridServer, identity: testUPN, rra: testRRA}, c)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["user"] != "Zoë" || m["password"] != "p\"w\\😀\x01" || m["domain"] != "" {
		t.Fatalf("decoded %v", m)
	}
	if _, err := buildInput(request{}, &ad.Credential{User: "a"}); err == nil {
		t.Fatal("empty password accepted")
	}
	if _, err := buildInput(request{}, &ad.Credential{User: "a", Password: []byte{0xff}}); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

// TestScriptIsFixed checks the script reads its data from standard input and
// that nothing in it is a placeholder for splicing.
func TestScriptIsFixed(t *testing.T) {
	s := EnableRemoteMailboxScript
	for _, want := range []string{"[Console]::In.ReadToEnd()", "-ConfigurationName Microsoft.Exchange", "-Authentication Kerberos",
		"Import-PSSession -Session $session -CommandName 'Get-RemoteMailbox', 'Enable-RemoteMailbox'", "Add-PSSnapin -Name '*RecipientManagement'",
		"Enable-RemoteMailbox -Identity $p.identity -RemoteRoutingAddress $p.remoteRoutingAddress", "Remove-PSSession", "'" + opEnable + "'"} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	for _, bad := range []string{"CredSSP", "Invoke-Expression", "%s", "{{", "AllowRedirection"} {
		if strings.Contains(s, bad) {
			t.Errorf("script contains %q", bad)
		}
	}
	if strings.ContainsRune(s, '\u2014') {
		t.Error("em dash in the script")
	}
}

func TestFakeAndRemoteAgreeOnCloudOnly(t *testing.T) {
	f := &Fake{D: Detection{Model: ModelCloudOnly}}
	if _, err := f.EnableRemoteMailbox(context.Background(), testUPN, testRRA); !errors.Is(err, ErrNotHybrid) {
		t.Fatal(err)
	}
}
