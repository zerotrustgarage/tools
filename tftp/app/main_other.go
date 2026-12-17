//go:build !windows && !linux

package main

import (
	"fmt"
	"os"
)

// The desktop app is built for Windows and Linux. On other platforms the
// ztg-tftp CLI covers the same sessions.
func main() {
	fmt.Fprintln(os.Stderr, "The ZTG TFTP desktop app runs on Windows and Linux. Use the ztg-tftp CLI on this platform.")
	os.Exit(1)
}
