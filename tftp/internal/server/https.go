package server

import (
	"context"
	"net"
)

// serveHTTPS serves HTTPS mode (T8, design section 19) on one listener. It must call s.wg.Done.
func (s *Server) serveHTTPS(ctx context.Context, ln *net.TCPListener) {
	defer s.wg.Done()
	ln.Close()
}
