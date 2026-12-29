package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// aToken is the token of the commands that a shell runs against its server.
	aToken = "secret-token"
	// longest is how long a command of a shell can take before it is interrupted. In a
	// bubble that is no time.
	longest = time.Hour
)

// shell runs commands in the process of the test. With a server in memory a test can run
// in a bubble, where nobody waits for the clock.
type shell struct {
	node http.RoundTripper
	// own says that a command uses the token of its profile, and not aToken.
	own bool
	// stdin has the lines of the standard input, and typed says that somebody types them
	// at a terminal.
	stdin string
	typed bool
	// until is a text on the standard output after which the command is interrupted.
	until string
}

// codeq runs a command line, without the word codeq in front of it.
func (s shell) codeq(t *testing.T, line string) ended {
	t.Helper()
	return s.run(t, shellWords(line))
}

func (s shell) run(t *testing.T, args []string) ended {
	t.Helper()
	root, a := newRootCmd()
	if s.node != nil {
		a.open = func(*tlsSettings) (http.RoundTripper, error) { return s.node, nil }
	}
	if s.node != nil && !s.own {
		args = append([]string{"--producer-token", aToken}, args...)
	}
	a.somebodyAnswers = func(*cobra.Command) bool { return s.typed }
	ctx, interrupt := context.WithTimeout(t.Context(), longest)
	defer interrupt()
	stdout, stderr := &watched{text: s.until, seen: make(chan struct{})}, &bytes.Buffer{}
	if s.until != "" {
		go func() {
			defer interrupt()
			select {
			case <-stdout.seen:
			case <-ctx.Done():
			}
		}()
	}
	root.SetArgs(args)
	root.SetIn(strings.NewReader(s.stdin))
	root.SetOut(stdout)
	root.SetErr(stderr)
	var done ended
	if cmd, err := root.ExecuteContextC(ctx); err != nil {
		a.report(cmd, err)
		done.status = 1
	}
	done.stdout, done.stderr = stdout.String(), stderr.String()
	if strings.Contains(done.stdout+done.stderr, aToken) {
		t.Errorf("codeq %q shows the token:\n%s%s", args, done.stdout, done.stderr)
	}
	return done
}

// node is a codeQ server in memory. It gives its replies one after the other, and the last
// one for good.
type node struct {
	replies []reply

	mu  sync.Mutex
	got []string // the method, the URI and the body of each request
}

// reply is what becomes of one request.
type reply struct {
	status int
	body   string
	// kind is the type of the body, unless that is JSON.
	kind string
	// location is where the server sends the client instead.
	location string
	// late is how long the server takes, and pause how long it stops in the middle of the
	// body.
	late, pause time.Duration
	// err breaks the connection off: before the request is sent when it is errNoServer.
	err error
}

// content returns the body of an answer to the request of ctx.
func (r *reply) content(ctx context.Context) io.Reader {
	if r.pause == 0 {
		return strings.NewReader(r.body)
	}
	half := len(r.body) / 2
	return io.MultiReader(strings.NewReader(r.body[:half]), paused{ctx, r.pause}, strings.NewReader(r.body[half:]))
}

// paused is the place in an answer where the server stops for a while.
type paused struct {
	ctx   context.Context
	pause time.Duration
}

func (p paused) Read([]byte) (int, error) {
	select {
	case <-time.After(p.pause):
		return 0, io.EOF
	case <-p.ctx.Done():
		return 0, p.ctx.Err()
	}
}

var (
	errNoServer = errors.New("dial tcp: connection refused")
	errCut      = errors.New("read tcp: connection reset by peer")
)

// replies returns what texts say. "200 {}" is an answer with its status and its body, where
// {id} is the ID that the command has made for the request. "backup" is an answer with a
// backup, and "307 http://other" a redirect. "40s 200 {}" is an answer that takes its time,
// "nobody" a server that is not there, and "cut" a connection that breaks once the request
// is sent.
func replies(t *testing.T, texts ...string) []reply {
	t.Helper()
	all := make([]reply, len(texts))
	for i, text := range texts {
		r := &all[i]
		first, rest, _ := strings.Cut(text, " ")
		if late, err := time.ParseDuration(first); err == nil {
			r.late = late
			first, rest, _ = strings.Cut(rest, " ")
		}
		var err error
		switch r.status, err = strconv.Atoi(first); {
		case first == "backup":
			r.status, r.body, r.kind = http.StatusOK, string(aBackup(t)), contentTar
		case first == "nobody":
			r.err = errNoServer
		case first == "cut":
			r.err = errCut
		case err != nil:
			t.Fatalf("%q is no reply", text)
		case r.status/100 == 3:
			r.location = rest
		default:
			r.body = rest
		}
	}
	return all
}

func (n *node) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	n.mu.Lock()
	n.got = append(n.got, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
	reply := reply{err: errNoServer} // which a test sees that has no reply for the request
	if len(n.replies) > 0 {
		reply = n.replies[min(len(n.got), len(n.replies))-1]
	}
	n.mu.Unlock()
	reply.body = strings.ReplaceAll(reply.body, "{id}", someID.FindString(string(body)))
	// The clients learn from the trace whether the server can have the request, and every
	// one of them has a trace.
	trace := httptrace.ContextClientTrace(r.Context())
	trace.GetConn(r.URL.Host)
	if errors.Is(reply.err, errNoServer) {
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
	return &http.Response{
		StatusCode: reply.status, Status: strconv.Itoa(reply.status) + " " + http.StatusText(reply.status), Request: r,
		Header: reply.header(), Body: io.NopCloser(reply.content(r.Context())),
	}, nil
}

// header returns the header of an answer of codeQ.
func (r *reply) header() http.Header {
	header := http.Header{"X-Request-Id": {"r-1"}}
	if r.body != "" {
		header.Set("Content-Type", firstNonEmpty(r.kind, contentJSON))
	}
	if r.location != "" {
		header.Set("Location", r.location)
	}
	if r.status == http.StatusUnauthorized {
		header.Set("WWW-Authenticate", "Bearer")
	}
	var refusal struct {
		Error             string
		RetryAfterSeconds int
	}
	_ = json.Unmarshal([]byte(r.body), &refusal)
	if wait, passes := domain.RetryAfter(&domain.Error{Code: refusal.Error}); passes {
		header.Set("Retry-After", strconv.Itoa(max(refusal.RetryAfterSeconds, int(wait.Seconds()))))
	}
	return header
}

// routes is a server in memory that has a node for each last segment of a path, for a
// client that sends several requests at the same time.
type routes map[string]*node

func (s routes) RoundTrip(r *http.Request) (*http.Response, error) {
	return s[path.Base(r.URL.Path)].RoundTrip(r)
}

// requests returns what the server was asked.
func (n *node) requests() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.got)
}
