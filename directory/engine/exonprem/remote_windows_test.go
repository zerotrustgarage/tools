//go:build windows

package exonprem

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
)

func decodeCommand(t *testing.T, enc string) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b)%2 != 0 {
		t.Fatalf("bad encoded command: %v", err)
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(u))
}

// TestCommandLineCarriesOnlyTheFixedScript checks the PowerShellRunner
// arguments for the Exchange script: the encoded command decodes to the fixed
// script, and no secret or data value is on the command line.
func TestCommandLineCarriesOnlyTheFixedScript(t *testing.T) {
	const secret = "Sup3r-Secret-Pw!"
	cred := &ad.Credential{User: "a-alex", Domain: "EXAMPLE", Password: []byte(secret)}
	req := request{server: "ex01.example.com", model: ModelHybridServer, identity: testUPN, rra: testRRA, dc: "dc01.example.com"}
	input, err := buildInput(req, cred)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(input), secret) {
		t.Fatal("input does not carry the password")
	}
	args := dirsync.PowerShellArgs(EnableRemoteMailboxScript)
	want := []string{"-NoProfile", "-NonInteractive", "-NoLogo", "-ExecutionPolicy", "Bypass", "-EncodedCommand"}
	if len(args) != len(want)+1 {
		t.Fatalf("args %q", args)
	}
	for i, w := range want {
		if args[i] != w {
			t.Fatalf("arg %d = %q, want %q", i, args[i], w)
		}
	}
	if got := decodeCommand(t, args[len(want)]); got != EnableRemoteMailboxScript {
		t.Fatal("encoded command does not decode to the fixed script")
	}
	if len(strings.Join(args, " ")) > 32000 {
		t.Fatal("command line too long for CreateProcess")
	}
	for _, a := range args {
		decoded := ""
		if a == args[len(want)] {
			decoded = decodeCommand(t, a)
		}
		for _, v := range []string{secret, "a-alex", "EXAMPLE", "ex01", "dc01", "alex.smith", "contoso"} {
			if strings.Contains(a, v) || strings.Contains(decoded, v) {
				t.Fatalf("secret or data value %q on the command line", v)
			}
		}
	}
}
