//go:debug fips140=on

// The desktop app runs the Go Cryptographic Module in FIPS 140-3 mode, like the CLI (whose go.mod sets
// godebug fips140=on), so its encrypted modes start (design section 19). Release builds also pin the
// CMVP-certified module with GOFIPS140.
package main
