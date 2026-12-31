package cli

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"time"
)

// turnedAway is the error of a request for which the server has refused the connection, as
// it does with a certificate that it does not take. It has not seen the request then.
type turnedAway struct{ said error }

func (e *turnedAway) Error() string { return e.said.Error() }

func (e *turnedAway) Unwrap() error { return e.said }

// outspoken is a transport that says why a server has refused a connection. With TLS 1.3
// the server looks at the certificate of the client when the first request is on its way
// already. Then net/http returns that it could not write, and not what the server has said.
type outspoken struct{ next http.RoundTripper }

// RoundTrip sends a request.
func (t outspoken) RoundTrip(r *http.Request) (*http.Response, error) {
	var got httptrace.GotConnInfo
	resp, err := t.next.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { got = info },
	})))
	// The server has accepted a connection that was in use before.
	if err == nil || got.Reused {
		return resp, err
	}
	if said := alert(err); said != nil {
		return nil, &turnedAway{said}
	}
	written, _ := errors.AsType[*net.OpError](err)
	if errors.Is(err, net.ErrClosed) || written != nil && written.Op == "write" {
		if said := lastAlert(got.Conn); said != nil {
			return nil, &turnedAway{said}
		}
	}
	return nil, err
}

// lastAlert returns what the server said as it ended a connection, or nil. It is for a
// connection that has failed: a Read there returns what came before that.
func lastAlert(conn net.Conn) error {
	secure, ok := conn.(*tls.Conn)
	if !ok {
		return nil
	}
	_ = secure.SetReadDeadline(time.Now().Add(time.Second))
	_, err := secure.Read(make([]byte, 1))
	return alert(err)
}

// alert returns what the other side of a TLS connection said as it ended that, or nil if
// err is not about that. It returns the words of the other side alone. When net/http has
// read them before it sends the request, its error has a word of its own in front of them,
// readLoopPeekFailLocked, which says nothing to whoever reads the reason.
func alert(err error) error {
	said, ok := errors.AsType[*net.OpError](err)
	if !ok || said.Op != "remote error" {
		return nil
	}
	return said
}
