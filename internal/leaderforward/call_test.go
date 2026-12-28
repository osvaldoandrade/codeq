package leaderforward

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const callPath = "/v1/codeq/admin/some-route"

type answer struct {
	Name string `json:"name"`
}

// call runs a Call inside a request of a client, as a handler does.
func call(t *testing.T, f *Forwarder, addr string, timeout time.Duration, in, out any) error {
	t.Helper()
	var err error
	e := gin.New()
	e.Use(middleware.RequestIDMiddleware(), middleware.TraceContextMiddleware())
	e.POST("/", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(WithCaller(c), timeout)
		defer cancel()
		err = f.Call(ctx, http.MethodPost, addr, callPath, in, out)
	})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("the body of the client"))
	for name, value := range map[string]string{
		headerAuthorization: testToken, headerRole: "ADMIN", "X-Request-Id": "req-1", "Cookie": "secret=1", headerContentType: "text/plain",
		"Traceparent": spans.TraceParent,
	} {
		req.Header.Set(name, value)
	}
	e.ServeHTTP(httptest.NewRecorder(), req)
	return err
}

func answering(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// Another node is asked in the name of the caller and does not ask further.
func TestCallSendsWhoAsks(t *testing.T) {
	spans.Discard(t)
	node := newLeader(t, answering(http.StatusOK, `{"name":"n2","more":1}`))
	f := newForwarder(t, "", nil, nil)
	var got answer
	if err := call(t, f, node.URL+"/base/", time.Minute, answer{Name: "n1"}, &got); err != nil || got.Name != "n2" {
		t.Fatalf("answer = %+v, %v", got, err)
	}
	seen := <-node.seen
	if seen.method != http.MethodPost || seen.uri != "/base"+callPath || strings.TrimSpace(seen.body) != `{"name":"n1"}` {
		t.Errorf("the node got %s %s %s", seen.method, seen.uri, seen.body)
	}
	for name, want := range map[string]string{
		headerAuthorization: testToken, headerRole: "ADMIN", "X-Request-Id": "req-1", "Traceparent": spans.TraceParent,
		headerContentType: "application/json", HeaderForwarded: "1", "Cookie": "",
	} {
		if v := seen.header.Get(name); v != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
	// Outside a request there is nobody to name, and a call can have no body.
	if err := f.Call(t.Context(), http.MethodGet, node.URL, callPath, nil, &got); err != nil {
		t.Fatal(err)
	}
	if seen := <-node.seen; seen.header.Get("Authorization") != "" || seen.body != "" || seen.header.Get(HeaderForwarded) != "1" {
		t.Errorf("a call of the node itself: %+v", seen)
	}
}

func TestCallKeepsTheErrorOfTheOtherNode(t *testing.T) {
	const page = "<html>Bad Gateway</html>"
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		code   *domain.Error
		says   string
	}{
		{"an error", answering(http.StatusConflict, `{"error":"quorum_at_risk","message":"n2 is the only voter"}`), domain.ErrQuorumAtRisk, "n2 is the only voter"},
		{"a token it does not know", answering(http.StatusUnauthorized, `{"error":"unauthorized","message":"unknown key"}`), domain.ErrUnauthorized, "does not accept the credentials of this request: unknown key"},
		{"a scope it does not grant", answering(http.StatusForbidden, `{"error":"forbidden","message":"no scope"}`), domain.ErrForbidden, "does not accept the credentials of this request: no scope"},
		{"a page of a proxy", answering(http.StatusBadGateway, page), domain.ErrFeatureUnavailable, `answers "502 Bad Gateway" and is no codeQ node`},
		{"an answer without a code", answering(http.StatusNotFound, `{"status":404}`), domain.ErrFeatureUnavailable, `answers "404 Not Found"`},
		{"a page with status 200", answering(http.StatusOK, page), domain.ErrFeatureUnavailable, `answers "200 OK"`},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, domain.ErrFeatureUnavailable, `answers "302 Found"`},
		{"an answer that breaks off", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"name":`))
		}, domain.ErrOutcomeUnknown, "has not answered: unexpected EOF"},
	} {
		node := newLeader(t, tc.answer)
		var got answer
		err := call(t, newForwarder(t, "", nil, nil), node.URL, time.Minute, nil, &got)
		if domain.CodeOf(err) != tc.code.Code || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), page) {
			t.Errorf("%s: %v with the code %s, want %s that says %q", tc.name, err, domain.CodeOf(err), tc.code.Code, tc.says)
		}
		if calls := node.calls.Load(); calls != 1 {
			t.Errorf("%s: the node was asked %d times", tc.name, calls)
		}
	}
}

// Whether a node may have carried out what it has not answered depends on
// whether it can have got the whole request.
func TestCallTellsAnUnknownOutcomeFromNone(t *testing.T) {
	f := newForwarder(t, "", nil, nil)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	var unanswered *CallError
	err := call(t, f, gone.URL, time.Minute, nil, nil)
	if !errors.As(err, &unanswered) || unanswered.Sent || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code || !strings.HasPrefix(err.Error(), gone.URL+" has not answered: dial tcp ") {
		t.Errorf("a node that is gone: %v with the code %s", err, domain.CodeOf(err))
	}

	release := make(chan struct{})
	slow := newLeader(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	err = call(t, f, slow.URL, 100*time.Millisecond, nil, nil)
	if !errors.As(err, &unanswered) || !unanswered.Sent || domain.CodeOf(err) != domain.ErrOutcomeUnknown.Code {
		t.Errorf("a node that is slow: %v with the code %s", err, domain.CodeOf(err))
	}
}

func TestCallRefusesWhatItCannotSend(t *testing.T) {
	f := newForwarder(t, "", nil, nil)
	if err := f.Call(t.Context(), http.MethodPost, "http://node", callPath, make(chan int), nil); err == nil {
		t.Error("a channel was sent")
	}
	if err := f.Call(t.Context(), http.MethodPost, "http://node:port", callPath, nil, nil); err == nil {
		t.Error("an address without a port number was called")
	}
}

// A route whose leader works for a while tells the follower how long to wait.
func TestLongerGivesTheLeaderTime(t *testing.T) {
	leader := newLeader(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		accepted(w, r)
	})
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	f.timeout = 50 * time.Millisecond
	patient := f.Longer(func(c *gin.Context) time.Duration {
		seconds, err := time.ParseDuration(c.Query("wait"))
		if err != nil {
			t.Error(err)
		}
		return seconds
	})
	if rec := do(engine(patient, nil), testRoute+"?wait=30s", `{}`, nil); rec.Code != http.StatusAccepted {
		t.Errorf("a patient follower answers %d %s", rec.Code, rec.Body)
	}
	if rec := do(engine(patient, nil), testRoute+"?wait=0s", `{}`, nil); rec.Code != http.StatusGatewayTimeout {
		t.Errorf("an impatient one answers %d %s", rec.Code, rec.Body)
	}
}
