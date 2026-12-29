package scripted

import (
	"context"
	"errors"
	"net"
	"sync"
)

// Listener takes the connections that its own DialContext makes, in memory.
//
// The one of google.golang.org/grpc/test/bufconn arms two timers for every connection that are
// due at once. In the virtual time of testing/synctest such a timer can crash the race detector
// of Go 1.26. That is issue 78156 of the Go project, which Go 1.27 repairs.
type Listener struct {
	came  chan net.Conn
	over  chan struct{}
	close func()
}

// Listen returns a Listener.
func Listen() *Listener {
	over := make(chan struct{})
	return &Listener{came: make(chan net.Conn), over: over, close: sync.OnceFunc(func() { close(over) })}
}

// DialContext returns the client's end of a connection once Accept has returned the other one.
func (l *Listener) DialContext(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.came <- server:
		return client, nil
	case <-l.over:
		return nil, errors.New("connection refused")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Accept waits for the next connection.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.came:
		return conn, nil
	case <-l.over:
		return nil, net.ErrClosed
	}
}

// Close ends Accept, and refuses every connection from then on.
func (l *Listener) Close() error {
	l.close()
	return nil
}

// Addr returns an address that nobody can use.
func (l *Listener) Addr() net.Addr { return &net.UnixAddr{Name: "memory", Net: "memory"} }
