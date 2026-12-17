package server_test

import (
	"fmt"
	"os"
	"testing"
)

// askpassEnv makes the test binary act as an OpenSSH askpass program: OpenSSH runs SSH_ASKPASS
// with the prompt as its argument, and a compiled program works where a shell script cannot
// (Windows OpenSSH starts askpass through CreateProcess).
const askpassEnv = "ZTG_TEST_ASKPASS"

func TestMain(m *testing.M) {
	if p, ok := os.LookupEnv(askpassEnv); ok {
		fmt.Println(p)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
