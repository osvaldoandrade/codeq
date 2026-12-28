package leaderforward

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	nodeA = "http://a:8080"
	nodeB = "http://b:8080"
)

// history is a group whose leader changes. Each entry says who leads from a time after
// the start of the test on: nobody (""), another node, or this one (selfURL).
type history struct {
	began   time.Time
	leaders []change
}

type change struct {
	after  time.Duration
	leader string
}

func (h *history) RequireWriteLeader() error {
	leader := ""
	for _, c := range h.leaders {
		if time.Since(h.began) >= c.after {
			leader = c.leader
		}
	}
	if leader == selfURL {
		return nil
	}
	return refusedBy{h, leader}
}

func (h *history) RequireCurrentLeader(context.Context) error { return h.RequireWriteLeader() }

func (h *history) LeadershipMark() leadership.Mark {
	return leadership.Mark{Term: 1, Leads: h.RequireWriteLeader() == nil}
}

func (h *history) ConfirmLeadership(context.Context, leadership.Mark) error {
	return h.RequireWriteLeader()
}

// cutOff is a group that this node leads for all it knows, and no majority confirms it.
type cutOff struct{ *history }

func (g cutOff) ConfirmLeadership(context.Context, leadership.Mark) error {
	return refusedBy{g.history, ""}
}

// refusedBy is the refusal of a group that can be asked again, as the store's.
type refusedBy struct {
	*history
	leader string
}

func (refusedBy) Error() string            { return "not leader" }
func (r refusedBy) LeaderHTTPAddr() string { return r.leader }

// node answers a request that it gets with a status and a body, or fails.
type node func(tries int) (status int, body string, err error)

func takes(int) (int, string, error)   { return http.StatusAccepted, `{"id":"t-1"}`, nil }
func refuses(int) (int, string, error) { return http.StatusServiceUnavailable, unavailable, nil }
func isDown(int) (int, string, error)  { return 0, "", errors.New("connection refused") }

func takesFrom(first int) node {
	return func(tries int) (int, string, error) {
		if tries < first {
			return refuses(tries)
		}
		return takes(tries)
	}
}

// errCut is the end of a connection that has taken the request.
var errCut = errors.New("connection reset")

// cluster is the other nodes, without a network, and what they have got.
type cluster struct {
	nodes map[string]node
	got   []seenRequest
	to    []string
}

func (n *cluster) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	to, tries := "http://"+req.URL.Host, 1
	for _, earlier := range n.to {
		if earlier == to {
			tries++
		}
	}
	status, answer, err := n.nodes[to](tries)
	if err == nil || errors.Is(err, errCut) {
		httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	}
	n.to = append(n.to, to)
	n.got = append(n.got, seenRequest{req.Method, req.URL.RequestURI(), string(body), req.Header})
	if err != nil {
		return nil, err
	}
	header := http.Header{"Content-Type": {"application/json"}}
	if status == http.StatusServiceUnavailable {
		header.Set("Retry-After", "1")
	}
	return &http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: header, Body: io.NopCloser(strings.NewReader(answer))}, nil
}

func (n *cluster) forwarder(groups ...Leadership) *Forwarder {
	return n.forwarderTo(map[string]string{selfID: selfURL, "a": nodeA, "b": nodeB}, groups...)
}

func (n *cluster) forwarderTo(peers map[string]string, groups ...Leadership) *Forwarder {
	return New(Config{
		Peers: nodes(peers), SelfID: selfID, Groups: groups, Transport: n, Logger: slog.New(slog.DiscardHandler),
	})
}

// late is a body that knows when it was read.
type late struct {
	io.Reader
	first time.Time
}

func (l *late) Read(p []byte) (int, error) {
	if l.first.IsZero() {
		l.first = time.Now()
	}
	return l.Reader.Read(p)
}

// refuseUnless is a handler that serves a request if this node leads a group, and
// otherwise fails as a write to the store of the group does.
func refuseUnless(group Leadership, served *int) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := group.RequireWriteLeader(); err != nil {
			WriteError(c, err)
			return
		}
		*served++
		c.String(299, "local")
	}
}

// A write that finds no leader, or one that does not take it, goes to the next one.
func TestAWriteWaitsForTheNextLeader(t *testing.T) {
	const ms = time.Millisecond
	cases := []struct {
		name    string
		leaders []change
		a, b    node
		// The answer, when it comes, and who was asked for it.
		status int
		within [2]time.Duration
		asked  string
	}{
		{"nobody leads for a moment", []change{{300 * ms, nodeB}}, isDown, takes, 202, [2]time.Duration{300 * ms, 350 * ms}, "b"},
		{"the leader hands over", []change{{0, nodeA}, {60 * ms, ""}, {100 * ms, nodeB}}, refuses, takes, 202, [2]time.Duration{100 * ms, 150 * ms}, "a b"},
		{"the leader is gone", []change{{0, nodeA}, {1000 * ms, ""}, {1500 * ms, nodeB}}, isDown, takes, 202, [2]time.Duration{1500 * ms, 1550 * ms}, "a a a b"},
		{"the leader hands over and keeps it", []change{{0, nodeA}}, takesFrom(2), takes, 202, [2]time.Duration{250 * ms, 300 * ms}, "a a"},
		{"nobody leads", nil, isDown, isDown, 503, [2]time.Duration{2000 * ms, 2000 * ms}, ""},
		{"the leader refuses all the time", []change{{0, nodeA}}, refuses, takes, 503, [2]time.Duration{2000 * ms, 2000 * ms}, "a a a a"},
		{"this node leads next", []change{{0, nodeA}, {40 * ms, selfURL}}, refuses, takes, 299, [2]time.Duration{40 * ms, 90 * ms}, "a"},
		{"this node leads after a moment", []change{{40 * ms, selfURL}}, isDown, isDown, 299, [2]time.Duration{40 * ms, 90 * ms}, ""},
	}
	for _, tc := range cases {
		for _, route := range []string{"single", "batch"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					others := &cluster{nodes: map[string]node{nodeA: tc.a, nodeB: tc.b}}
					group := &history{time.Now(), tc.leaders}
					f, served := others.forwarder(group), 0
					gate := map[string]gin.HandlerFunc{"single": f.Single(), "batch": f.Batch()}[route]
					rec, body := httptest.NewRecorder(), &late{Reader: strings.NewReader(`{"command":"c"}`)}
					engine(gate, refuseUnless(group, &served)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, testRoute, body))

					took := time.Since(group.began)
					if rec.Code != tc.status || took < tc.within[0] || took > tc.within[1] {
						t.Errorf("%d %s after %s, want %d after %s to %s", rec.Code, rec.Body, took, tc.status, tc.within[0], tc.within[1])
					}
					asked := strings.NewReplacer("http://", "", ":8080", "").Replace(strings.Join(others.to, " "))
					if asked != tc.asked {
						t.Errorf("the request went to %q, want %q", asked, tc.asked)
					}
					for _, got := range others.got {
						if got.body != `{"command":"c"}` || got.header.Get(HeaderForwarded) != "1" {
							t.Errorf("a leader got %+v", got)
						}
					}
					if tc.status == http.StatusServiceUnavailable {
						expectUnavailable(t, rec, tc.name)
					}
					if wantServed := tc.status == 299; (served == 1) != wantServed || served > 1 {
						t.Errorf("this node served the request %d times", served)
					}
					if len(tc.leaders) > 0 && body.first.Sub(group.began) < tc.leaders[0].after {
						t.Error("the body was read before anybody led")
					}
				})
			})
		}
	}
}

// Nothing waits for a leader that would not get the request, or not do anything with it.
func TestWhatDoesNotWaitForALeader(t *testing.T) {
	longer := func(*gin.Context) time.Duration { return 0 }
	nobody := []change{}
	cases := []struct {
		name   string
		gate   func(*Forwarder) gin.HandlerFunc
		group  []change
		header map[string]string
		a      node
		status int
	}{
		{"claim", (*Forwarder).Claim, nobody, nil, takes, 503},
		{"claim that the leader refuses", (*Forwarder).Claim, []change{{0, nodeA}}, nil, refuses, 503},
		{"read", (*Forwarder).Read, nobody, nil, takes, 503},
		{"backup", func(f *Forwarder) gin.HandlerFunc { return f.Stream(time.Minute) }, nobody, nil, takes, 503},
		{"backup that the leader refuses", func(f *Forwarder) gin.HandlerFunc { return f.Stream(time.Minute) }, []change{{0, nodeA}}, nil, refuses, 503},
		{"change of the members", func(f *Forwarder) gin.HandlerFunc { return f.Longer(longer) }, nobody, nil, takes, 503},
		{"passed on by another node", (*Forwarder).Single, nobody, map[string]string{HeaderForwarded: "1"}, takes, 503},
		{"batch passed on by another node", (*Forwarder).Batch, nobody, map[string]string{HeaderForwarded: "1"}, takes, 503},
		{"may have been written", (*Forwarder).Single, []change{{0, nodeA}}, nil, func(int) (int, string, error) { return 0, "", errCut }, 502},
		{"an address of nobody", (*Forwarder).Single, []change{{0, "http://stranger:8080"}}, nil, takes, 503},
		{"refused for another reason", (*Forwarder).Single, []change{{0, nodeA}}, nil, func(int) (int, string, error) { return 503, errorBody(domain.ErrFeatureUnavailable), nil }, 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				others := &cluster{nodes: map[string]node{nodeA: tc.a}}
				group, served := &history{time.Now(), tc.group}, 0
				rec := do(engine(tc.gate(others.forwarder(group)), refuseUnless(group, &served)), testRoute, `{}`, tc.header)
				if took := time.Since(group.began); rec.Code != tc.status || took != 0 || len(others.to) > 1 {
					t.Errorf("%d %s after %s and %d requests, want %d at once", rec.Code, rec.Body, took, len(others.to), tc.status)
				}
			})
		})
	}
}

// A cluster can do without raft.peerHTTPAddrs when its clients find the leader themselves.
// They go on to the next node after a refusal, which must not take two seconds: this node
// passes nothing on, whoever leads next.
func TestANodeThatKnowsNoAddressRefusesAtOnce(t *testing.T) {
	led, unknown := []change{{0, selfURL}}, []change{{0, ""}}
	for name, peers := range map[string]map[string]string{
		"no address at all": {},
		"only its own":      {selfID: selfURL},
		"one of no use":     {selfID: selfURL, "a": "a:8080"},
		"its own for all":   {selfID: selfURL, "a": selfURL, "b": selfURL},
	} {
		for route, gate := range map[string]func(*Forwarder) gin.HandlerFunc{"single": (*Forwarder).Single, "batch": (*Forwarder).Batch} {
			for groups, others := range map[string][][]change{"one group": nil, "it leads another group": {led}} {
				t.Run(name+"/"+route+"/"+groups, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						began, served := time.Now(), 0
						asked := &history{began, unknown}
						all := []Leadership{asked}
						for _, leaders := range others {
							all = append(all, &history{began, leaders})
						}
						f := (&cluster{}).forwarderTo(peers, all...)
						rec := do(engine(gate(f), refuseUnless(asked, &served)), testRoute, `{}`, nil)
						if expectUnavailable(t, rec, name); time.Since(began) != 0 {
							t.Errorf("refused after %s, want at once", time.Since(began))
						}
					})
				})
			}
		}
	}
}

// With several groups the handler finds out which one a request is about, and the wait is
// for the leader of that one.
func TestAWriteWaitsForTheLeaderOfItsGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		others := &cluster{nodes: map[string]node{nodeA: refuses, nodeB: takes}}
		began := time.Now()
		first, second := &history{began, []change{{0, nodeA}}}, &history{began, []change{{0, ""}, {200 * time.Millisecond, nodeB}}}
		served := 0
		rec := do(engine(others.forwarder(first, second).Single(), refuseUnless(second, &served)), testRoute, `{}`, nil)
		if took := time.Since(began); rec.Code != http.StatusAccepted || took > 250*time.Millisecond || strings.Join(others.to, " ") != nodeB {
			t.Errorf("%d %s after %s from %v", rec.Code, rec.Body, took, others.to)
		}
	})
	// A batch goes to one node. Two leaders that are known do not become one by waiting.
	synctest.Test(t, func(t *testing.T) {
		others, began := &cluster{}, time.Now()
		rec := do(engine(others.forwarder(follower(nodeA), follower(nodeB)).Batch(), nil), testRoute, `{}`, nil)
		if expectUnavailable(t, rec, "two leaders"); time.Since(began) != 0 {
			t.Errorf("refused after %s", time.Since(began))
		}
	})
	// An error that does not name its group cannot be asked again.
	synctest.Test(t, func(t *testing.T) {
		others, began := &cluster{nodes: map[string]node{nodeA: isDown}}, time.Now()
		gate := others.forwarder(leaderGroup, follower(nodeA)).Single()
		rec := do(engine(gate, func(c *gin.Context) { WriteError(c, hintErr(nodeA)) }), testRoute, `{}`, nil)
		if expectUnavailable(t, rec, "opaque"); time.Since(began) != 0 {
			t.Errorf("refused after %s", time.Since(began))
		}
	})
}

// A node of several groups can become the leader of the one that a request is about after
// the handler has run. The request then starts over, as if another node had sent it.
func TestAWriteStartsOverOnTheNextLeader(t *testing.T) {
	const path, body = testRoute + "/t-1/result", `{"status":"COMPLETED"}`
	for _, withAPI := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			others := &cluster{nodes: map[string]node{nodeA: refuses}}
			group, served := &history{time.Now(), []change{{0, nodeA}, {30 * time.Millisecond, selfURL}}}, 0
			f := others.forwarder(leaderGroup, group)

			var runs []seenRequest
			var relayed []bool
			e := engine(f.Single(), nil)
			e.Use(func(c *gin.Context) {
				got, _ := io.ReadAll(c.Request.Body)
				c.Request.Body = io.NopCloser(bytes.NewReader(got))
				runs = append(runs, seenRequest{c.Request.Method, c.Request.RequestURI, string(got), c.Request.Header.Clone()})
				c.Next()
				relayed = append(relayed, Relayed(c))
			})
			e.POST(testRoute+"/:id/result", f.Single(), refuseUnless(group, &served))
			if withAPI {
				f.ServeHere(e)
			}
			rec := do(e, path, body, map[string]string{"X-Request-Id": "r-1", "Authorization": testToken})
			if !withAPI {
				expectUnavailable(t, rec, "without an API to start over")
				return
			}
			if rec.Code != 299 || served != 1 || len(runs) != 2 {
				t.Fatalf("%d %s, served %d times in %d runs", rec.Code, rec.Body, served, len(runs))
			}
			second := runs[1]
			if second.method != http.MethodPost || second.uri != path || second.body != body {
				t.Errorf("the second run got %+v", second)
			}
			for name, want := range map[string]string{HeaderForwarded: "1", "X-Request-Id": "r-1", "Authorization": testToken} {
				if got := second.header.Get(name); got != want {
					t.Errorf("the second run got %s %q, want %q", name, got, want)
				}
			}
			// The second run ends first. What a request leaves behind besides its answer,
			// an entry of the audit trail for example, is its business alone.
			if relayed[0] || !relayed[1] {
				t.Errorf("the runs were relayed: %v, want only the first one", relayed)
			}
		})
	}
	var none *Forwarder
	none.ServeHere(http.NotFoundHandler()) // a node without Raft has no forwarder
}

// This node leads when a request comes, and answers it from its store without a commit:
// with what is there, or with a refusal. Before a majority has confirmed the leadership it
// moves to another node. The answer is dropped then, and the request goes to the next
// leader as if this node had never led.
func TestAnAnswerThatNobodyConfirmsWaitsForTheNextLeader(t *testing.T) {
	const ms, own = time.Millisecond, 0
	cases := []struct {
		name    string
		leaders []change
		cutOff  bool
		status  int // own is the answer of this node
		within  [2]time.Duration
		asked   string
		runs    int // how often this node has served the request
	}{
		{"another node leads next", []change{{0, selfURL}, {5 * ms, ""}, {100 * ms, nodeB}}, false, 202, [2]time.Duration{100 * ms, 150 * ms}, nodeB, 1},
		{"this node leads again", []change{{0, selfURL}, {5 * ms, ""}, {100 * ms, selfURL}}, false, own, [2]time.Duration{110 * ms, 160 * ms}, "", 2},
		{"nobody leads", []change{{0, selfURL}, {5 * ms, ""}}, false, 503, [2]time.Duration{2000 * ms, 2000 * ms}, "", 1},
		{"nobody else is known", []change{{0, selfURL}}, true, 503, [2]time.Duration{10 * ms, 10 * ms}, "", 1},
	}
	for _, tc := range cases {
		for name, answer := range map[string]struct {
			gate   func(*Forwarder) gin.HandlerFunc
			status int
		}{
			"a task":             {(*Forwarder).Single, http.StatusOK},
			"a refusal":          {(*Forwarder).Single, http.StatusConflict},
			"a batch":            {(*Forwarder).Batch, http.StatusOK},
			"a refusal of batch": {(*Forwarder).Batch, http.StatusNotFound},
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					others, h := &cluster{nodes: map[string]node{nodeB: takes}}, &history{time.Now(), tc.leaders}
					var group Leadership = h
					if tc.cutOff {
						group = cutOff{h}
					}
					f, runs := others.forwarder(group), 0
					e := engine(answer.gate(f), func(c *gin.Context) {
						runs++
						c.Header("X-From-The-Old-Store", strconv.Itoa(runs))
						time.Sleep(10 * ms)
						c.String(answer.status, "local")
					})
					f.ServeHere(e)
					rec := do(e, testRoute, `{}`, nil)
					status := cmp.Or(tc.status, answer.status)
					if took := time.Since(h.began); rec.Code != status || took < tc.within[0] || took > tc.within[1] {
						t.Errorf("%d %s after %s, want %d after %s to %s", rec.Code, rec.Body, took, status, tc.within[0], tc.within[1])
					}
					if asked := strings.Join(others.to, " "); asked != tc.asked || runs != tc.runs {
						t.Errorf("the request went to %q and ran here %d times, want %q and %d", asked, runs, tc.asked, tc.runs)
					}
					want := ""
					if tc.status == own {
						want = "2" // the header of the answer that was dropped is gone
					}
					if got := strings.Join(rec.Header().Values("X-From-The-Old-Store"), " "); got != want {
						t.Errorf("the answer has the headers %q of this node, want %q", got, want)
					}
				})
			})
		}
	}
}

// A wait ends with the client.
func TestAWaitEndsWithTheClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		others, group, served := &cluster{}, &history{began: time.Now()}, 0
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, testRoute, strings.NewReader(`{}`))
		engine(others.forwarder(group).Single(), refuseUnless(group, &served)).ServeHTTP(httptest.NewRecorder(), req)
		if took := time.Since(group.began); took != 100*time.Millisecond {
			t.Errorf("the request ended after %s, its client had gone after 100ms", took)
		}
	})
}

// patient is a leader that answers after five seconds.
type patient struct{}

func (patient) RoundTrip(req *http.Request) (*http.Response, error) {
	httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(5 * time.Second):
		return &http.Response{StatusCode: http.StatusAccepted, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody}, nil
	}
}

// A node that stops does not wait for a claim that it has passed on, and for every other
// request it does.
func TestClaimsThatWerePassedOnEndWithTheNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gate   func(*Forwarder) gin.HandlerFunc
		status int
		// waiting is how long a request takes that waits when the node stops after a
		// second, and later is how long the next one takes.
		waiting, later time.Duration
	}{
		{"claim", (*Forwarder).Claim, http.StatusNoContent, time.Second, 0},
		{"create", (*Forwarder).Single, http.StatusAccepted, 5 * time.Second, 5 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			stops, stop := context.WithCancel(t.Context())
			f := New(Config{
				Peers: nodes(map[string]string{selfID: selfURL, "a": nodeA}), SelfID: selfID, Transport: patient{},
				Groups: []Leadership{follower(nodeA)}, Logger: slog.New(slog.DiscardHandler), ClaimsUntil: stops,
			})
			e := engine(tc.gate(f), nil)
			time.AfterFunc(time.Second, stop)
			for _, after := range []time.Duration{tc.waiting, tc.later} {
				began := time.Now()
				rec := do(e, testRoute, `{"waitSeconds":30}`, nil)
				if took := time.Since(began); rec.Code != tc.status || took != after || rec.Body.Len() > 0 {
					t.Errorf("%s: %d %s after %s, want %d after %s", tc.name, rec.Code, rec.Body, took, tc.status, after)
				}
			}
		})
	}
}
