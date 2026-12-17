package server

import "time"

// SetFTPFailureDelay shortens the failed-login delay for a test and returns a restore function.
func SetFTPFailureDelay(d time.Duration) func() {
	old := ftpFailureDelay
	ftpFailureDelay = d
	return func() { ftpFailureDelay = old }
}

// SetSFTPWriteIdle shortens the idle limit for open SFTP uploads and returns a restore function.
func SetSFTPWriteIdle(d time.Duration) func() {
	old := sftpWriteIdle
	sftpWriteIdle = d
	return func() { sftpWriteIdle = old }
}
