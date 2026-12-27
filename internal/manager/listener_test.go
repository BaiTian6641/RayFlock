// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"net"
	"net/http"
)

// ServeTestPipe keeps TLS and the normal Manager lifecycle in tests on
// systems where the sandbox denies binding loopback sockets.
func (s *Server) ServeTestPipe(ctx context.Context, client *http.Client) {
	l := &pipeListener{incoming: make(chan net.Conn), done: make(chan struct{})}
	client.Transport.(*http.Transport).DialContext = l.dial
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serveLocked(ctx, l)
}

type pipeListener struct {
	incoming chan net.Conn
	done     chan struct{}
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8443}
}

func (l *pipeListener) Close() error {
	close(l.done)
	return nil
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}
