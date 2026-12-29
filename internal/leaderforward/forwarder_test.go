package leaderforward

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	_ "github.com/osvaldoandrade/codeq/internal/observability/metrics" // registers codeq_leader_forward_total
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testToken       = "Bearer super-secret-binding-token"
	testRoute       = "/v1/codeq/tasks"
	selfID          = "codeq-0"
	peerOneID       = "codeq-1"
	peerOneURL      = "http://codeq-1.codecloud-queue.svc.cluster.local:8080"
	userinfoPeerURL = "http://user:pw@codeq-1:8080"
	selfURL         = "http://codeq-0.codecloud-queue.svc.cluster.local:8080"
)

// unavailable is the body of every 503 this package writes.
var unavailable = errorBody(domain.ErrLeaderUnavailable)

func errorBody(e *domain.Error) string {
	b, err := json.Marshal(e)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// fakeGroup is one Raft group: err is why this node may not write to it, and
// behind is why its store is not current although this node leads. lost is
// what a majority answers when the node asks whether it still leads, and asked
// counts how often it did.
type fakeGroup struct {
	err, behind, lost error
	asked             *atomic.Int32
}

func (g fakeGroup) RequireWriteLeader() error { return g.err }

func (g fakeGroup) LeadershipMark() leadership.Mark {
	return leadership.Mark{Term: 1, Leads: g.err == nil}
}

func (g fakeGroup) ConfirmLeadership(context.Context, leadership.Mark) error {
	if g.asked != nil {
		g.asked.Add(1)
	}
	return g.lost
}

func (g fakeGroup) RequireCurrentLeader(context.Context) error {
	if g.err != nil {
		return g.err
	}
	return g.behind
}

type hintErr string

func (h hintErr) Error() string          { return "raft: not leader" }
func (h hintErr) LeaderHTTPAddr() string { return string(h) }

func follower(leaderURL string) Leadership { return fakeGroup{err: hintErr(leaderURL)} }

var leaderGroup Leadership = fakeGroup{}

type seenRequest struct {
	method, uri, body string
	header            http.Header
}

// leaderServer records every request and answers with fn.
type leaderServer struct {
	*httptest.Server
	calls atomic.Int32
	seen  chan seenRequest
}

func newLeader(t *testing.T, fn http.HandlerFunc) *leaderServer {
	t.Helper()
	l := &leaderServer{seen: make(chan seenRequest, 8)}
	l.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		l.seen <- seenRequest{r.Method, r.URL.RequestURI(), string(b), r.Header.Clone()}
		fn(w, r)
	}))
	t.Cleanup(l.Close)
	return l
}

func accepted(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "http://must-not-leak")
	w.Header().Set("Set-Cookie", "a=b")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"id":"t-1"}`))
}

func newForwarder(t *testing.T, leaderURL string, groups []Leadership, logs io.Writer) *Forwarder {
	t.Helper()
	peers := map[string]string{selfID: selfURL, peerOneID: peerOneURL}
	if leaderURL != "" {
		peers["codeq-2"] = leaderURL
	}
	if logs == nil {
		logs = io.Discard
	}
	return New(Config{
		Peers:   nodes(peers),
		SelfID:  selfID,
		Groups:  groups,
		Logger:  slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Timeout: 2 * time.Second,
		// await_test.go has the tests of the wait.
		LeaderWait: 10 * time.Millisecond,
	})
}

// nodes returns the same addresses every time, as a cluster does that nobody
// changes.
func nodes(addrs map[string]string) func() map[string]string {
	return func() map[string]string { return addrs }
}

// engine registers route with the given gate; the local handler answers
// 299 so tests can tell local execution from a relayed answer.
func engine(gate gin.HandlerFunc, local gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(middleware.RequestIDMiddleware())
	if local == nil {
		local = func(c *gin.Context) {
			b, _ := io.ReadAll(c.Request.Body)
			c.String(299, "local:%d", len(b))
		}
	}
	e.POST(testRoute, gate, local)
	e.POST(testRoute+"/claim", gate, local)
	return e
}

func do(e *gin.Engine, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", testToken)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func expectUnavailable(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != unavailable {
		t.Fatalf("%s: status %d body %s, want 503 %s", label, rec.Code, rec.Body.String(), unavailable)
	}
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("%s: Retry-After = %q, want 1", label, rec.Header().Get("Retry-After"))
	}
	if rec.Header().Get("Location") != "" {
		t.Fatalf("%s: Location header leaked: %q", label, rec.Header().Get("Location"))
	}
}

func TestForwardPreservesRequestAndRelaysAnswer(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	e := engine(f.Single(), func(c *gin.Context) { t.Error("follower ran the controller") })
	body := `{"command":"cflow-executar","payload":{"k":"v"}}`
	rec := do(e, testRoute+"?trace=1&x=%2Fy", body, map[string]string{
		"Cookie": "session=1", "X-Forwarded-For": "203.0.113.9", "X-Request-Id": "req-42", "X-Custom": "nope",
	})
	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"t-1"}` {
		t.Fatalf("relayed %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Location") != "" || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("response headers not allow-listed: %v", rec.Header())
	}
	s := <-leader.seen
	if s.method != http.MethodPost || s.uri != testRoute+"?trace=1&x=%2Fy" || s.body != body {
		t.Fatalf("leader saw %s %s %q", s.method, s.uri, s.body)
	}
	if s.header.Get("Authorization") != testToken || s.header.Get(HeaderForwarded) != "1" || s.header.Get("X-Request-Id") != "req-42" {
		t.Fatalf("forwarded headers wrong: %v", s.header)
	}
	for _, h := range []string{"Cookie", "X-Forwarded-For", "X-Custom"} {
		if s.header.Get(h) != "" {
			t.Fatalf("header %s must not be forwarded", h)
		}
	}
}

// TestRelayedMarksOnlyTheLeadersAnswer: what runs around the gate learns
// whether the leader ran the request, also when it refused it.
func TestRelayedMarksOnlyTheLeadersAnswer(t *testing.T) {
	conflict := newLeader(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusConflict) })
	elsewhere := newLeader(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://must-not-leak")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	stopped := newLeader(t, accepted)
	stopped.Close()
	for _, tc := range []struct {
		name   string
		leader string
		group  Leadership
		status int
		want   bool
	}{
		{"the leader answers", conflict.URL, follower(conflict.URL), http.StatusConflict, true},
		{"this node leads and answers", conflict.URL, leaderGroup, 299, false},
		{"a redirect of the leader is refused here", elsewhere.URL, follower(elsewhere.URL), http.StatusServiceUnavailable, false},
		{"the leader cannot be reached", stopped.URL, follower(stopped.URL), http.StatusServiceUnavailable, false},
	} {
		f := newForwarder(t, tc.leader, []Leadership{tc.group}, nil)
		got := false
		rec := do(engine(func(c *gin.Context) {
			f.Single()(c)
			got = Relayed(c)
		}, nil), testRoute, `{}`, nil)
		if rec.Code != tc.status || got != tc.want {
			t.Errorf("%s: status %d, Relayed = %v; want %d and %v", tc.name, rec.Code, got, tc.status, tc.want)
		}
	}
}

// TestForwardKeepsTheTraceContext: the leader gets the trace context the
// request has on this node, so that what the leader does continues the trace.
func TestForwardKeepsTheTraceContext(t *testing.T) {
	spans.Discard(t)
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(middleware.TraceContextMiddleware())
	e.POST(testRoute, f.Single(), func(*gin.Context) { t.Error("follower ran the controller") })
	do(e, testRoute, `{}`, map[string]string{"traceparent": spans.TraceParent, "tracestate": spans.TraceState})
	if got := (<-leader.seen).header; got.Get("traceparent") != spans.TraceParent || got.Get("tracestate") != spans.TraceState {
		t.Fatalf("the leader got the trace context %q %q", got.Get("traceparent"), got.Get("tracestate"))
	}
	do(e, testRoute, `{}`, nil)
	if got := (<-leader.seen).header; got.Get("traceparent") != "" || got.Get("tracestate") != "" {
		t.Fatalf("a request without a trace reached the leader with %q %q", got.Get("traceparent"), got.Get("tracestate"))
	}
}

func TestForwardedRequestIsNeverForwardedAgain(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	before := forwardCount(t, testRoute, resultLoop)
	for _, gate := range []gin.HandlerFunc{f.Single(), f.Batch(), f.Claim()} {
		rec := do(engine(gate, nil), testRoute, `{}`, map[string]string{HeaderForwarded: "1"})
		expectUnavailable(t, rec, "loop")
	}
	if leader.calls.Load() != 0 {
		t.Fatalf("leader contacted %d times", leader.calls.Load())
	}
	if got := forwardCount(t, testRoute, resultLoop) - before; got != 3 {
		t.Fatalf("loop metric delta = %v, want 3", got)
	}
}

// forwardCount scrapes codeq_leader_forward_total{route,result} from the
// default registry, as Prometheus would.
func forwardCount(t *testing.T, route, result string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	prefix := `codeq_leader_forward_total{result="` + result + `",route="` + route + `"} `
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, prefix); ok {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return n
		}
	}
	return 0
}

func TestForwardedHeaderOnLeaderRunsLocally(t *testing.T) {
	f := newForwarder(t, "", []Leadership{leaderGroup}, nil)
	rec := do(engine(f.Single(), nil), testRoute, `{"a":1}`, map[string]string{HeaderForwarded: "1"})
	if rec.Code != 299 || rec.Body.String() != "local:7" {
		t.Fatalf("leader did not run locally: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOnlyExactConfiguredPeersAreTargets(t *testing.T) {
	leader := newLeader(t, accepted)
	cases := map[string]string{
		"unconfigured host": "http://attacker.example:8080",
		"trailing slash":    leader.URL + "/",
		"self":              selfURL,
		"empty hint":        "",
	}
	for name, hint := range cases {
		f := newForwarder(t, leader.URL, []Leadership{follower(hint)}, nil)
		expectUnavailable(t, do(engine(f.Batch(), nil), testRoute, `{}`, nil), name)
	}
	if leader.calls.Load() != 0 {
		t.Fatalf("leader contacted %d times", leader.calls.Load())
	}
}

// Nodes join and leave while this one runs, and the credentials of a client go
// to a node only while it is in the cluster.
func TestTargetsFollowTheMembersOfTheCluster(t *testing.T) {
	leader := newLeader(t, accepted)
	peers := map[string]string{selfID: selfURL}
	f := New(Config{Peers: func() map[string]string { return peers }, SelfID: selfID, Groups: []Leadership{follower(leader.URL)}})
	e := engine(f.Batch(), nil)
	expectUnavailable(t, do(e, testRoute, `{}`, nil), "before the leader joined")
	peers = map[string]string{selfID: selfURL, "codeq-3": leader.URL}
	if rec := do(e, testRoute, `{}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("after the leader joined: %d %s", rec.Code, rec.Body.String())
	}
	peers = map[string]string{selfID: selfURL}
	expectUnavailable(t, do(e, testRoute, `{}`, nil), "after the leader left")
	if got := leader.calls.Load(); got != 1 {
		t.Fatalf("the leader got %d requests, want 1", got)
	}
}

func TestMalformedPeerURLsAreExcluded(t *testing.T) {
	for _, bad := range []string{"ftp://codeq-1:8080", userinfoPeerURL, "http://codeq-1:8080?x=1", "http://codeq-1:8080#f", "codeq-1:8080", "http://"} {
		f := New(Config{Peers: nodes(map[string]string{peerOneID: bad}), SelfID: selfID})
		if f.allowedTarget(bad) {
			t.Fatalf("malformed peer %q accepted", bad)
		}
	}
	if !validPeerURL("https://codeq-1.codecloud-queue.svc.cluster.local:8443") {
		t.Fatal("https peer rejected")
	}
}

func TestRedirectFromLeaderIsNeverRelayedOrFollowed(t *testing.T) {
	var hops atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hops.Add(1) }))
	defer elsewhere.Close()
	leader := newLeader(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	expectUnavailable(t, do(engine(f.Single(), nil), testRoute, `{}`, nil), "redirect")
	if hops.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestLeaderUnavailableAnswerIsRelayed(t *testing.T) {
	leader := newLeader(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(unavailable))
	})
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	expectUnavailable(t, do(engine(f.Single(), nil), testRoute, `{}`, nil), "relayed 503")
}

// TestThe401OfTheLeaderKeepsItsChallenge: a token can expire on the way.
func TestThe401OfTheLeaderKeepsItsChallenge(t *testing.T) {
	const challenge = `Bearer realm="codeq", error="invalid_token"`
	leader := newLeader(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	})
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	rec := do(engine(f.Single(), nil), testRoute, `{}`, nil)
	if got := rec.Header().Get("WWW-Authenticate"); rec.Code != http.StatusUnauthorized || got != challenge {
		t.Fatalf("relayed %d with the challenge %q, want 401 with %q", rec.Code, got, challenge)
	}
}

func TestTransportFailureIsRetryable(t *testing.T) {
	leader := newLeader(t, accepted)
	url := leader.URL
	leader.Close()
	f := newForwarder(t, url, []Leadership{follower(url)}, nil)
	expectUnavailable(t, do(engine(f.Single(), nil), testRoute, `{}`, nil), "closed leader")
}

// TestAConnectionServesMoreThanOneRequest: the second time that many requests come at
// once, they find the connections of the first.
func TestAConnectionServesMoreThanOneRequest(t *testing.T) {
	const atOnce = 200
	var (
		opened  atomic.Int32
		arrived sync.WaitGroup
	)
	leader := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Done()
		arrived.Wait()
		accepted(w, r)
	}))
	leader.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	leader.Start()
	defer leader.Close()
	e := engine(newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil).Batch(), nil)
	for round := range 3 {
		arrived.Add(atOnce)
		var answered sync.WaitGroup
		for range atOnce {
			answered.Go(func() {
				if rec := do(e, testRoute, "{}", nil); rec.Code != http.StatusAccepted {
					t.Errorf("round %d: %d %s", round, rec.Code, rec.Body)
				}
			})
		}
		answered.Wait()
		if got := opened.Load(); got != atOnce {
			t.Fatalf("round %d: %d connections for %d requests at once", round, got, atOnce)
		}
	}
}

func TestTimeoutAndClaimWaitExtension(t *testing.T) {
	leader := newLeader(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		accepted(w, r)
	})
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	f.timeout = 100 * time.Millisecond
	// The request reached the leader before the timeout: ambiguous, 504.
	expectAmbiguous(t, do(engine(f.Single(), nil), testRoute, `{}`, nil), http.StatusGatewayTimeout, domain.ErrLeaderForwardTimeout, "timeout")
	// waitSeconds=1 extends the claim budget to 1.1 s.
	rec := do(engine(f.Claim(), nil), testRoute+"/claim", `{"waitSeconds":1}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("claim with wait: %d %s", rec.Code, rec.Body.String())
	}
}

// A node that loses the leadership forwards the claims that wait on it. The
// new leader is asked for the rest of the wait only, so the caller never waits
// longer than waitSeconds; every other field reaches it as it was sent.
func TestClaimForwardedInTheMiddleOfItsWait(t *testing.T) {
	const sent = `{"waitSeconds":10,"commands":["a","b"],"leaseSeconds":60}`
	cases := []struct {
		name, body string
		waited     time.Duration
		want       string
	}{
		{"on arrival", sent, 0, sent},
		{"within the first second", sent, 900 * time.Millisecond, sent},
		{"later", sent, 3500 * time.Millisecond, `{"commands":["a","b"],"leaseSeconds":60,"waitSeconds":7}`},
		{"when it is over", sent, 11 * time.Second, `{"commands":["a","b"],"leaseSeconds":60,"waitSeconds":0}`},
		{"above the cap", `{"waitSeconds":300}`, 5 * time.Second, `{"waitSeconds":25}`},
		{"field in another case", `{"WaitSeconds":10}`, 4 * time.Second, `{"waitSeconds":6}`},
		{"without a wait", `{"leaseSeconds":60}`, 5 * time.Second, `{"leaseSeconds":60}`},
	}
	for _, tc := range cases {
		leader := newLeader(t, accepted)
		f := newForwarder(t, leader.URL, []Leadership{leaderGroup}, nil)
		e := engine(f.Claim(), func(c *gin.Context) {
			st := stateFrom(c)
			st.arrived = st.arrived.Add(-tc.waited)
			HandleNotLeader(c, hintErr(leader.URL))
		})
		if rec := do(e, testRoute+"/claim", tc.body, nil); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if got := (<-leader.seen).body; got != tc.want {
			t.Errorf("%s: the leader got %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := withField([]byte("not json"), "waitSeconds", "3"); string(got) != "not json" {
		t.Errorf("an unreadable body was changed to %s", got)
	}
}

func TestClaimWaitSeconds(t *testing.T) {
	cases := map[string]int{`{"waitSeconds":10}`: 10, `{"waitSeconds":45}`: 30, `{"waitSeconds":-3}`: 0, `{}`: 0, `not json`: 0, ``: 0}
	for body, want := range cases {
		if got := claimWaitSeconds([]byte(body)); got != want {
			t.Fatalf("claimWaitSeconds(%q) = %d, want %d", body, got, want)
		}
	}
}

func TestBodyLimitOnlyAppliesToForwarding(t *testing.T) {
	leader := newLeader(t, accepted)
	big := strings.Repeat("x", int(MaxBodyBytes)+1)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	rec := do(engine(f.Single(), nil), testRoute, big, nil)
	if rec.Code != http.StatusRequestEntityTooLarge || rec.Body.String() != errorBody(errTooLargeToForward) {
		t.Fatalf("oversize forward: %d %s", rec.Code, rec.Body.String())
	}
	if leader.calls.Load() != 0 {
		t.Fatal("oversize body was forwarded")
	}
	// The leader itself keeps reading the whole body (no new limit).
	local := newForwarder(t, "", []Leadership{leaderGroup}, nil)
	rec = do(engine(local.Single(), nil), testRoute, big, nil)
	if rec.Code != 299 || rec.Body.String() != "local:"+strconv.Itoa(len(big)) {
		t.Fatalf("leader body handling changed: %d %s", rec.Code, rec.Body.String())
	}
	// Exactly MaxBodyBytes is forwarded intact.
	rec = do(engine(f.Single(), nil), testRoute, big[:MaxBodyBytes], nil)
	if rec.Code != http.StatusAccepted || len((<-leader.seen).body) != int(MaxBodyBytes) {
		t.Fatalf("limit-sized body not forwarded: %d", rec.Code)
	}
}

func TestDecisionMatrix(t *testing.T) {
	cases := []struct {
		name string
		kind routeKind
		v    view
		want decision
	}{
		{"no raft", kindGated, view{}, decideLocal},
		{"leader", kindGated, view{groups: 1, leads: 1}, decideLocal},
		{"partial leader", kindGated, view{groups: 4, leads: 1}, decideLocal},
		{"follower unified", kindGated, view{groups: 1, target: "u", unified: true}, decideForward},
		{"single split", kindSingle, view{groups: 4}, decideLocal},
		{"gated split", kindGated, view{groups: 4}, decideUnavailable},
	}
	for _, tc := range cases {
		if got := decide(tc.kind, tc.v); got != tc.want {
			t.Fatalf("%s: decide = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLeadershipView(t *testing.T) {
	a, b := "http://a:8080", "http://b:8080"
	cases := []struct {
		name    string
		groups  []Leadership
		leads   int
		unified bool
		target  string
	}{
		{"one group follower", []Leadership{follower(a)}, 0, true, a},
		{"mux shards same leader", []Leadership{follower(a), follower(a)}, 0, true, a},
		{"mux shards split leaders", []Leadership{follower(a), follower(b)}, 0, false, a},
		{"leads one shard", []Leadership{leaderGroup, follower(a)}, 1, false, a},
		{"election", []Leadership{follower("")}, 0, false, ""},
		{"opaque error", []Leadership{fakeGroup{err: errors.New("boom")}}, 0, false, ""},
	}
	for _, tc := range cases {
		f := New(Config{Groups: tc.groups})
		v := f.leadership()
		if v.leads != tc.leads || v.unified != tc.unified || v.target != tc.target || v.groups != len(tc.groups) {
			t.Fatalf("%s: view = %+v", tc.name, v)
		}
	}
}

func TestSplitLeadershipGatesBatchesButNotSingleWrites(t *testing.T) {
	split := []Leadership{follower("http://a:8080"), follower("http://b:8080")}
	f := New(Config{Groups: split})
	expectUnavailable(t, do(engine(f.Batch(), nil), testRoute, `{}`, nil), "batch split")
	if rec := do(engine(f.Single(), nil), testRoute, `{}`, nil); rec.Code != 299 {
		t.Fatalf("single write must run locally under split leadership: %d", rec.Code)
	}
}

func TestHandleNotLeader(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{leaderGroup}, nil)
	// The gate runs locally (leader); the controller then hits a not-leader
	// error, e.g. leadership moved after the gate.
	e := engine(f.Single(), func(c *gin.Context) {
		if !HandleNotLeader(c, hintErr(leader.URL)) {
			t.Error("hint not handled")
		}
	})
	if rec := do(e, testRoute, `{"command":"c"}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("reactive forward: %d %s", rec.Code, rec.Body.String())
	}
	if (<-leader.seen).body != `{"command":"c"}` {
		t.Fatal("reactive forward lost the body")
	}
	// Without a gate (no Raft) a hint is a 503, never a 307.
	e = engine(func(c *gin.Context) { c.Next() }, func(c *gin.Context) { HandleNotLeader(c, hintErr(leader.URL)) })
	expectUnavailable(t, do(e, testRoute, `{}`, nil), "no forwarder")
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if HandleNotLeader(c, errors.New("other")) {
		t.Fatal("non-leader error handled")
	}
}

// TestUnknownOutcomeIsNeverForwarded: one write of the request may have been
// applied before another one found that this node no longer leads. Sending the
// request to the leader would run the first write a second time.
func TestUnknownOutcomeIsNeverForwarded(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{leaderGroup}, nil)
	unknown := fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown)
	for name, err := range map[string]error{
		"alone":                   unknown,
		"and then not the leader": errors.Join(unknown, hintErr(leader.URL)),
		"after not the leader":    errors.Join(hintErr(leader.URL), unknown),
	} {
		rec := do(engine(f.Single(), func(c *gin.Context) { WriteError(c, err) }), testRoute, `{}`, nil)
		if rec.Code != http.StatusGatewayTimeout || rec.Body.String() != errorBody(domain.ErrOutcomeUnknown) || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("%s: %d %s, headers %v", name, rec.Code, rec.Body.String(), rec.Header())
		}
	}
	if got := leader.calls.Load(); got != 0 {
		t.Fatalf("the leader received %d requests, want none", got)
	}
}

func TestWriteErrorForwardsARefusedWriteAndAnswersTheRest(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{leaderGroup}, nil)
	answer := func(err error) *httptest.ResponseRecorder {
		return do(engine(f.Single(), func(c *gin.Context) { WriteError(c, err, gin.H{"index": 2}) }), testRoute, `{}`, nil)
	}
	if rec := answer(hintErr(leader.URL)); rec.Code != http.StatusAccepted || leader.calls.Load() != 1 {
		t.Fatalf("refused write: %d %s after %d calls of the leader", rec.Code, rec.Body.String(), leader.calls.Load())
	}
	if rec := answer(domain.ErrTaskNotFound); rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"task_not_found","index":2,"message":"no such task"}` {
		t.Fatalf("other error: %d %s", rec.Code, rec.Body.String())
	}
}

func TestNilForwarderPassesThrough(t *testing.T) {
	var f *Forwarder
	for _, gate := range []gin.HandlerFunc{f.Single(), f.Batch(), f.Claim()} {
		if rec := do(engine(gate, nil), testRoute, `{}`, nil); rec.Code != 299 {
			t.Fatalf("nil forwarder changed routing: %d", rec.Code)
		}
	}
}

func TestLogsNeverContainCredentials(t *testing.T) {
	var logs bytes.Buffer
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, &logs)
	e := engine(f.Single(), nil)
	do(e, testRoute, `{"secret":"payload"}`, nil)
	do(e, testRoute, `{"secret":"payload"}`, map[string]string{HeaderForwarded: "1"})
	f2 := newForwarder(t, leader.URL, []Leadership{follower("http://attacker.example")}, &logs)
	do(engine(f2.Single(), nil), testRoute, `{}`, nil)
	out := logs.String()
	if !strings.Contains(out, `"event":"codeq_leader_forward"`) || !strings.Contains(out, `"result":"loop"`) {
		t.Fatalf("missing forward log lines: %s", out)
	}
	for _, secret := range []string{"super-secret-binding-token", "Bearer", "payload", "Authorization"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log leaked %q: %s", secret, out)
		}
	}
	if n := strings.Count(out, "\n"); n != 3 {
		t.Fatalf("want one log line per forward decision, got %d: %s", n, out)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("client reset") }

func TestUnreadableBodyIsRejected(t *testing.T) {
	f := New(Config{Groups: []Leadership{leaderGroup}})
	e := engine(f.Single(), nil)
	req := httptest.NewRequest(http.MethodPost, testRoute, errReader{})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unreadable body: %d", rec.Code)
	}
}

// A node that has just won an election may miss what the previous leader
// committed, and handlers read before they write. The request waits for the
// store to catch up, and no handler runs when it cannot.
func TestWriteWaitsUntilTheLeaderIsCurrent(t *testing.T) {
	behind := fakeGroup{behind: errors.New("barrier timed out")}
	leader := newLeader(t, accepted)
	for name, gate := range map[string]func(*Forwarder) gin.HandlerFunc{
		"single": (*Forwarder).Single, "batch": (*Forwarder).Batch, "claim": (*Forwarder).Claim,
	} {
		f := newForwarder(t, leader.URL, []Leadership{behind}, nil)
		expectUnavailable(t, do(engine(gate(f), func(*gin.Context) { t.Errorf("%s: the handler ran on a store that is behind", name) }), testRoute, `{}`, nil), name)

		f = newForwarder(t, leader.URL, []Leadership{fakeGroup{}}, nil)
		if rec := do(engine(gate(f), nil), testRoute, `{}`, nil); rec.Code != 299 {
			t.Fatalf("%s: a current leader answered %d, want the local handler", name, rec.Code)
		}
	}
}

// The leadership can be lost while the request waits. It then follows the
// leader, with its body, like a request that found a follower at once.
func TestWriteFollowsTheLeaderThatWonMeanwhile(t *testing.T) {
	leader := newLeader(t, accepted)
	f := newForwarder(t, leader.URL, []Leadership{fakeGroup{behind: hintErr(leader.URL)}}, nil)
	rec := do(engine(f.Single(), func(*gin.Context) { t.Error("the handler ran on a node that no longer leads") }), testRoute, `{"command":"c"}`, nil)
	if rec.Code != http.StatusAccepted || (<-leader.seen).body != `{"command":"c"}` {
		t.Fatalf("forward after a lost leadership: %d %s", rec.Code, rec.Body.String())
	}
}

// With several groups the one a request touches is not known at the door. A
// group that cannot catch up must not refuse the requests of the others;
// storage gates the exact group.
func TestAGroupThatIsBehindDoesNotRefuseTheOthers(t *testing.T) {
	f := New(Config{Groups: []Leadership{fakeGroup{behind: errors.New("barrier timed out")}, leaderGroup, follower("http://a:8080")}})
	for _, gate := range []gin.HandlerFunc{f.Single(), f.Batch(), f.Claim()} {
		if rec := do(engine(gate, nil), testRoute, `{}`, nil); rec.Code != 299 {
			t.Fatalf("answered %d, want the local handler", rec.Code)
		}
	}
}

// messageOf returns the ID under which a publish reached the leader.
func messageOf(t *testing.T, body string) string {
	t.Helper()
	var sent struct {
		MessageID string `json:"messageId"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("the leader got %q: %v", body, err)
	}
	return sent.MessageID
}

// The leader gets every message with an ID, and everything else as it was sent.
func TestForwardedPublishHasAMessageID(t *testing.T) {
	leader := newLeader(t, accepted)
	e := engine(newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil).Publish(), nil)
	forwarded := func(body string) string {
		t.Helper()
		if rec := do(e, testRoute, body, nil); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
		return (<-leader.seen).body
	}
	ids := map[string]bool{}
	for _, body := range []string{`{"payload":{"n":1.50,"messageId":"inner"}}`, `{"payload":{"n":1.50,"messageId":"inner"},"messageId":""}`, `{"MESSAGEID":null,"payload":{"n":1.50,"messageId":"inner"}}`} {
		got := forwarded(body)
		id := messageOf(t, got)
		if parsed, err := uuid.Parse(id); err != nil || parsed.Version() != 7 || ids[id] {
			t.Errorf("%s got the ID %q", body, id)
		}
		ids[id] = true
		if want := fmt.Sprintf(`{"messageId":%q,"payload":{"n":1.50,"messageId":"inner"}}`, id); got != want {
			t.Errorf("the leader got %s, want %s", got, want)
		}
	}
	// What the publisher named, and what the leader refuses, goes as it is.
	for _, body := range []string{`{ "payload":1, "messageId":"order-1" }`, `{"MessageId":"order-1"}`, `{"messageId":7}`, `null`, `[]`, `{`, ``} {
		if got := forwarded(body); got != body {
			t.Errorf("the leader got %q, want %q", got, body)
		}
	}
	// Only a publish names something.
	single := engine(newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil).Single(), nil)
	do(single, testRoute, `{"payload":1}`, nil)
	if got := (<-leader.seen).body; got != `{"payload":1}` {
		t.Errorf("a create reached the leader as %s", got)
	}
}

// When the answer of the leader is lost, the message may be stored. The follower
// tells the publisher the ID to repeat it with, the one the leader got.
func TestLostAnswerOfAPublishNamesTheMessage(t *testing.T) {
	leader := newLeader(t, func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
	})
	e := engine(newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil).Publish(), nil)
	for _, body := range []string{`{"payload":1}`, `{"payload":1,"messageId":"order-1"}`} {
		rec := do(e, testRoute, body, nil)
		var answer struct{ Error, MessageID string }
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		sent := messageOf(t, (<-leader.seen).body)
		if rec.Code != http.StatusBadGateway || answer.Error != domain.ErrLeaderForwardInterrupted.Code || answer.MessageID == "" || answer.MessageID != sent {
			t.Errorf("%s: %d %s, and the leader got %q", body, rec.Code, rec.Body, sent)
		}
	}
}

// The node that stores the message chooses its ID, so the body is left alone.
func TestPublishOnTheLeaderIsNotChanged(t *testing.T) {
	local := func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		c.String(299, "%s", body)
	}
	for name, f := range map[string]*Forwarder{"leader": newForwarder(t, "", []Leadership{leaderGroup}, nil), "no raft": nil} {
		if rec := do(engine(f.Publish(), local), testRoute, `{"payload":1}`, nil); rec.Code != 299 || rec.Body.String() != `{"payload":1}` {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
