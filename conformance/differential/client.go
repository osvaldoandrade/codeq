package differential

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// authorization is the header with the token.
const (
	authorization = "Authorization"
	contentType   = "Content-Type"
)

// request is a step for one server, with its references filled in.
type request struct {
	method, path, body string
	header             http.Header
}

// answer is what a server said, and the time in which it did so: every time that it read
// from its clock for the request lies between begin and end.
type answer struct {
	status     int
	header     http.Header
	body       []byte
	begin, end time.Time
	// failure is set when there was no answer.
	failure error
}

func (a *answer) String() string {
	if a.failure != nil {
		return "no answer: " + a.failure.Error()
	}
	return fmt.Sprintf("%d %s", a.status, short(string(a.body), 1500))
}

// code is the status, and the code of an error behind it.
func (a *answer) code() string {
	var refused struct{ Error string }
	if a.status < http.StatusBadRequest || json.Unmarshal(a.body, &refused) != nil {
		return strconv.Itoa(a.status)
	}
	return strconv.Itoa(a.status) + " " + refused.Error
}

// requestOf fills in a step. The token is the same for both servers.
func requestOf(op *Op, token string, e *expansion) *request {
	r := &request{method: op.Method, path: e.expand(op.Path), body: e.expand(op.Body), header: http.Header{}}
	if token != "" {
		r.header.Set(authorization, token)
	}
	if op.Body != "" {
		r.header.Set(contentType, "application/json")
	}
	for name, value := range op.Header {
		if value == "" {
			r.header.Del(name)
			continue
		}
		r.header.Set(name, e.expand(value))
	}
	return r
}

func (s *server) send(ctx context.Context, r *request) *answer {
	a := &answer{begin: time.Now()}
	defer func() { a.end = time.Now() }()
	// #nosec G704 -- the address is that of a server that this test has started.
	req, err := http.NewRequestWithContext(ctx, r.method, "http://"+s.node.Address+r.path, strings.NewReader(r.body))
	if err != nil {
		a.failure = err
		return a
	}
	req.Header = r.header
	// #nosec G704 -- see above.
	resp, err := s.client.Do(req)
	if err != nil {
		a.failure = err
		return a
	}
	defer resp.Body.Close()
	a.status, a.header = resp.StatusCode, resp.Header
	a.body, a.failure = io.ReadAll(resp.Body)
	return a
}
