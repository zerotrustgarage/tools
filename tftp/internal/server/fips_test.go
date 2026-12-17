package server

import "testing"

// TestFIPSMode holds the owner's requirement that encrypted modes run in FIPS 140-3 mode (section 19):
// go.mod sets fips140=on for every build and test, and release builds also pin the certified module.
func TestFIPSMode(t *testing.T) {
	on, version := FIPS()
	if !on {
		t.Fatal("FIPS 140-3 mode is off; go.mod must keep godebug fips140=on")
	}
	t.Log("Go Cryptographic Module", version)
}

func TestEncryptedModesNeedFIPSAndCredentials(t *testing.T) {
	for _, p := range []string{FTPS, HTTPS, SCP, SFTP} {
		s := &Server{config: Config{Protocol: p}}
		if e := s.validateCredentialed(false); e == nil {
			t.Fatalf("%s started without credentials", p)
		}
		s.config.User, s.config.Password = Credentials()
		if e := s.validateCredentialed(true); e == nil {
			t.Fatalf("%s ran as a service", p)
		}
		s.config.AcceptCleartext = true
		if e := s.validateCredentialed(false); e == nil {
			t.Fatalf("%s accepted a cleartext acceptance", p)
		}
		s.config.AcceptCleartext = false
		if e := s.validateCredentialed(false); e != nil {
			t.Fatalf("%s: %v", p, e)
		}
		if !Encrypted(p) || label(p) == "" {
			t.Fatalf("%s is not labeled as encrypted", p)
		}
	}
}
