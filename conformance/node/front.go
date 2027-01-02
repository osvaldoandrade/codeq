package node

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// front stands before the HTTP API of a server and holds every request and every answer to
// the OpenAPI document. It has an address of its own, which the clients and the other nodes
// of a cluster use, and listens there while the server runs.
type front struct {
	node    *Node
	address string
	checked *openapi.Checked
	meddle  atomic.Pointer[Middleware]
	down    atomic.Pointer[http.Handler]

	mu     sync.Mutex
	server *httptest.Server
}

// roundTrip is a function that sends requests.
type roundTrip func(*http.Request) (*http.Response, error)

// RoundTrip calls the function.
func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Middleware answers a request in the place of a server, or passes it on to next.
type Middleware func(w http.ResponseWriter, r *http.Request, next http.Handler)

func newFront(n *Node, address string) *front {
	f := &front{node: n, address: address}
	transport := &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: true}
	n.tb.Cleanup(transport.CloseIdleConnections)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: n.scheme(), Host: n.Address})
			// A query that is wrong is for the server to refuse.
			r.Out.Host, r.Out.URL.RawQuery = r.In.Host, r.In.URL.RawQuery
		},
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if n.Client != nil {
				return n.Client.Transport.RoundTrip(r)
			}
			return transport.RoundTrip(r)
		}),
		FlushInterval: -1,
		// Every HTTP server adds the date below the handlers, where the checker does not see
		// it in Go. Here it does, and the document is right to say nothing about it.
		ModifyResponse: func(answer *http.Response) error {
			if answer.Header.Get("Date") == "" {
				n.tb.Errorf("%s %s: the answer has no date", answer.Request.Method, answer.Request.URL.Path)
			}
			answer.Header.Del("Date")
			return nil
		},
		// The server can be down on purpose. Whoever asked sees a connection that breaks.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			stand, known := r.Context().Value(standInKey{}).(*standIn)
			if down := f.down.Load(); known && down != nil && errors.Is(err, syscall.ECONNREFUSED) {
				stand.unchecked()
				(*down).ServeHTTP(stand.client, r)
				return
			}
			panic(http.ErrAbortHandler)
		},
	}
	f.checked = openapi.Check(n.tb, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent := &sentBody{body: r.Body}
		defer func() { _ = sent.Close() }()
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = sent
		}
		proxy.ServeHTTP(w, r)
	}))
	return f
}

// sentBody is the body of a request on its way to the server. A server may answer before it has
// read all of it, and whoever sends it can go on with that for a while. Nobody reads it any more
// once it is closed, so that the checker can look at what was sent.
type sentBody struct {
	mu     sync.Mutex
	body   io.ReadCloser
	closed bool
}

// Read reads from the body, unless it is closed.
func (s *sentBody) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	return s.body.Read(p)
}

// Close waits for a Read that has begun, and ends the body.
func (s *sentBody) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.body == nil {
		return nil
	}
	s.closed = true
	return s.body.Close()
}

func (f *front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if meddle := f.meddle.Load(); meddle != nil {
		(*meddle)(w, r, http.HandlerFunc(f.check))
		return
	}
	f.check(w, r)
}

func (f *front) check(w http.ResponseWriter, r *http.Request) {
	ctx, unchecked := context.WithCancel(r.Context())
	defer unchecked()
	f.checked.ServeHTTP(w, r.WithContext(context.WithValue(ctx, standInKey{}, &standIn{client: w, unchecked: unchecked})))
}

// standInKey finds the standIn of a request in its context.
type standInKey struct{}

// standIn lets somebody else answer a request whose server is down. No server has said it, so
// the document need not know it: the checker passes over a request that has ended.
type standIn struct {
	client    http.ResponseWriter
	unchecked context.CancelFunc
}

// open has the front listen, unless it does already.
func (f *front) open() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.server != nil {
		return
	}
	var listener net.Listener
	if !wait.Poll(wait.DefaultTimeout, func() (ok bool) {
		var err error
		listener, err = net.Listen("tcp", f.address) //nolint:noctx // it is the address of this test
		return err == nil
	}) {
		f.node.tb.Fatalf("nobody can listen at %s", f.address)
	}
	f.server = &httptest.Server{Listener: listener, Config: &http.Server{Handler: f, ReadHeaderTimeout: time.Minute}}
	f.server.Start()
}

// close ends the front and its connections. Whoever connects is refused then.
func (f *front) close() {
	if f.down.Load() != nil {
		return
	}
	f.end()
}

func (f *front) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.server == nil {
		return
	}
	// The listener first: a request that is ended here may be sent again at once.
	_ = f.server.Listener.Close()
	f.server.CloseClientConnections()
	f.server.Close()
	f.server = nil
}

// URL returns the address of the API through a proxy that fails the test for a request or an
// answer that is not as the OpenAPI document says. It stays the same when the server is
// started again. While the server is down nobody listens there, as at its own address.
func (n *Node) URL() string { return "http://" + n.front.address }

// Move gives the server another URL. Its old one breaks the connections it has, and nobody
// listens there any more.
func (n *Node) Move() {
	n.tb.Helper()
	n.front.end()
	n.front.address = Addresses(n.tb, 1)[0]
	if n.Running() || n.front.down.Load() != nil {
		n.front.open()
	}
}

// Allow lets the requests have parameters and fields with these names, which the document
// does not mention.
func (n *Node) Allow(names ...string) { n.front.checked.Allow(names...) }

// Saw reports whether an operation of the document was answered with this status.
func (n *Node) Saw(o *openapi.Operation, status int) bool { return n.front.checked.Saw(o, status) }

// Meddle puts a middleware before the server, or takes it away when it is nil. It sees what
// reaches the server through URL, which is also how the nodes of a cluster call each other.
func (n *Node) Meddle(with Middleware) {
	if with == nil {
		n.front.meddle.Store(nil)
		return
	}
	n.front.meddle.Store(&with)
}

// WhileDown answers the requests to URL while the server is down. Without it they are refused.
func (n *Node) WhileDown(answer http.Handler) {
	n.front.down.Store(&answer)
	n.front.open()
}

// Unplug breaks the connections of everybody who came through URL, and refuses new ones. It
// lasts until the server is started again.
func (n *Node) Unplug() { n.front.end() }

// Unavailable is how a node answers that knows no leader. A follower that still takes this
// node for the leader passes it on, so it is an answer that a client may get.
var Unavailable http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"error":"leader_unavailable","message":"down"}`))
})
