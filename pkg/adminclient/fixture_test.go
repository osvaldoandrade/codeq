package adminclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// reply is what becomes of one request.
type reply struct {
	status int
	body   string
	// after is the header Retry-After.
	after string
	// late is how long the server works before it answers.
	late time.Duration
	// err breaks the connection off: before the request is sent when it is errNobody.
	err error
	// from is the body of an answer that is not simply body.
	from io.Reader
}

var (
	errNobody = errors.New("connection refused")
	errBroken = errors.New("connection reset by peer")
)

// requestID is the ID that every answer has in its header.
const requestID = "r-1"

// refusal is an error of the server.
func refusal(status int, code string) reply {
	return reply{status: status, body: `{"error":"` + code + `","message":"because"}`}
}

var (
	done     = reply{status: http.StatusOK, body: `{}`}
	noLeader = refusal(http.StatusServiceUnavailable, "leader_unavailable")
)

// nodes are the servers behind the addresses of a client. They give their replies one
// after another, whichever of them is asked, and the last one for good.
type nodes struct {
	replies []reply

	mu   sync.Mutex
	got  []string // the method, the path and the body of each request
	whom []string // the address of each request
}

func (n *nodes) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	n.mu.Lock()
	n.got = append(n.got, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
	n.whom = append(n.whom, r.URL.Host)
	reply := n.replies[min(len(n.got), len(n.replies))-1]
	n.mu.Unlock()

	trace := httptrace.ContextClientTrace(r.Context())
	trace.GetConn(r.URL.Host)
	if errors.Is(reply.err, errNobody) {
		return nil, reply.err
	}
	trace.WroteHeaders()
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	select {
	case <-time.After(reply.late):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if reply.err != nil {
		return nil, reply.err
	}
	answer := &http.Response{StatusCode: reply.status, Status: http.StatusText(reply.status), Header: http.Header{"X-Request-Id": {requestID}}, Request: r}
	if reply.after != "" {
		answer.Header.Set("Retry-After", reply.after)
	}
	if reply.from == nil {
		reply.from = strings.NewReader(reply.body)
	}
	answer.Body = io.NopCloser(reply.from)
	return answer, nil
}

// requests returns what the nodes were asked.
func (n *nodes) requests() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.got)
}

// client returns a client of nodes with these addresses, for a test in a bubble.
func (n *nodes) client(t *testing.T, addresses string) *Client {
	t.Helper()
	c, err := New(Config{HTTPBaseURL: addresses, HTTPTransport: n, Token: "secret", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// within is a context that ends after a time.
func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}
