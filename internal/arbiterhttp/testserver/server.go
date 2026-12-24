// Package testserver runs HTTP fixtures without requiring loopback socket access.
package testserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Start temporarily routes the client's requests to handler. Tests sharing a
// client must not run in parallel.
func Start(t *testing.T, client *http.Client, handler http.Handler) string {
	t.Helper()
	old := client.Transport
	tr := old.(*http.Transport).Clone()
	client.Transport = tr
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		client.Transport = old
	})
	return Serve(t, tr, handler)
}

// Serve uses a fresh transport and a real HTTP server over in-memory connections.
func Serve(t *testing.T, tr *http.Transport, handler http.Handler) string {
	t.Helper()
	l := &listener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: handler}}
	tr.DialContext = l.dial
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

type listener struct {
	once  sync.Once
	conns chan net.Conn
	done  chan struct{}
}

func (l *listener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *listener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
	case <-l.done:
	}
	client.Close()
	server.Close()
	return nil, net.ErrClosed
}
