package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// maxSilence is how long nothing may move on a connection before the client gives the
// request up. A request that the server holds on purpose, as it does a long poll, has
// that time in addition.
const maxSilence = 15 * time.Second

// exchange is one request and its answer. It ends them when nothing has moved for too
// long, and knows whether the request can have reached the server.
type exchange struct {
	ctx    context.Context
	caller context.Context
	cancel context.CancelCauseFunc
	idle   *time.Timer
	// silence is how long nothing may move, and wait how long the server may hold
	// the request.
	silence, wait time.Duration

	// asked says that the transport reports what it does, and written that it has
	// written the headers. A server does nothing about a request without them.
	asked, written atomic.Bool
}

// errSilent is why an exchange was ended.
var errSilent = errors.New("no answer in time")

func newExchange(caller context.Context, silence, wait time.Duration) *exchange {
	e := &exchange{caller: caller, silence: silence, wait: wait}
	ctx, cancel := context.WithCancelCause(caller)
	e.cancel = cancel
	e.idle = time.AfterFunc(wait+silence, func() { cancel(errSilent) })
	e.ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) {
			e.asked.Store(true)
			e.moved()
		},
		WroteHeaders: func() { e.written.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { e.idle.Reset(e.wait + e.silence) },
	})
	return e
}

func (e *exchange) end() {
	e.idle.Stop()
	e.cancel(nil)
}

// moved notes that bytes have come or gone. When the transport does not report what it
// does, as one of the caller may, the server can have begun to wait at any time.
func (e *exchange) moved() {
	if !e.asked.Load() {
		e.idle.Reset(e.wait + e.silence)
		return
	}
	e.idle.Reset(e.silence)
}

// failure is the error of an exchange that broke off with err. The request is unsent
// only if the transport has said so.
func (e *exchange) failure(node string, err error) *Failure {
	sent := !e.asked.Load() || e.written.Load()
	switch {
	case e.caller.Err() != nil:
		return &Failure{Sent: sent, Err: Ended(e.caller)}
	case errors.Is(context.Cause(e.ctx), errSilent):
		err = errSilent
	}
	return &Failure{Sent: sent, Err: fmt.Errorf("%s: %w", node, err)}
}

// tracked is a body that tells its exchange when something of it moves.
type tracked struct {
	io.Reader
	moved func()
}

func (t *tracked) Read(p []byte) (int, error) {
	n, err := t.Reader.Read(p)
	if n > 0 {
		t.moved()
	}
	return n, err
}

// download has the body of an answer read. The reader may take its time: only the server
// is to go on within the time that it has for an answer.
func (e *exchange) download(node string, body io.Reader, read func(body io.Reader) error) error {
	from := &source{Reader: body, exchange: e}
	err := read(from)
	if from.err != nil {
		return e.failure(node, from.err).Err
	}
	return err
}

// source is the body of a download.
type source struct {
	io.Reader
	exchange *exchange
	// err is why the body could not be read to its end.
	err error
}

func (s *source) Read(p []byte) (int, error) {
	s.exchange.idle.Reset(s.exchange.wait + s.exchange.silence)
	n, err := s.Reader.Read(p)
	s.exchange.idle.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// NewTransport returns the transport of a client that was given none. It keeps a
// connection for every request that is under way at the same time: a worker has one
// long poll for each free handler.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   1024,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialer.Timeout,
		ExpectContinueTimeout: time.Second,
		// All requests can share one connection with HTTP/2. When the network of
		// the server is gone, it is found out by a ping and not used again.
		HTTP2: &http.HTTP2Config{SendPingTimeout: maxSilence, PingTimeout: maxSilence},
	}
}
