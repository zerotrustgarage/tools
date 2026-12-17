package server

import (
	"context"
	"errors"
	"net"
)

// sshState holds the SSH server configuration of an SCP or SFTP session (T9 and T11, section 19).
type sshState struct{}

func (s *Server) prepareSSH() error { return errors.New("SCP and SFTP modes are not built yet") }

// acceptSSH serves SCP or SFTP on one listener. It must call s.wg.Done.
func (s *Server) acceptSSH(ctx context.Context, ln *net.TCPListener) {
	defer s.wg.Done()
	ln.Close()
}
