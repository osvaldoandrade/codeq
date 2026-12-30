package raft

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// The goroutine in which a leader reads the answers of a follower returns at the
// first one that is not a success. Here it is held at that answer until the
// sender has filled the pipeline, as it can when it is the faster of the two.
// The sender then waited for ever: the follower got no more entries, and the
// leader could not shut down (#849).
func TestAFullPipelineDoesNotHoldUpTheLeader(t *testing.T) {
	answers := map[string]lastAnswer{
		"the follower refuses an entry":   {func(resp *hraft.AppendEntriesResponse) { resp.Success = false }, nil},
		"the follower knows a newer term": {func(resp *hraft.AppendEntriesResponse) { resp.Term++ }, hraft.ErrLeadershipLost},
	}
	// The transport that holds the reader stands for any other wrapper.
	orders := map[string]func(ours networkTransport, held *heldReader) networkTransport{
		"another wrapper around ours": func(ours networkTransport, held *heldReader) networkTransport {
			held.networkTransport = ours
			return held
		},
		"another wrapper inside ours": func(ours networkTransport, held *heldReader) networkTransport {
			held.networkTransport = ours.(*heartbeatTransport).networkTransport.(pipelineTransport).networkTransport
			return guarded(held)
		},
	}
	for answer, last := range answers {
		for order, wrap := range orders {
			t.Run(answer+", "+order, func(t *testing.T) {
				// The clock of the bubble moves only while everybody waits, so no
				// result depends on the speed of the machine.
				synctest.Test(t, func(t *testing.T) {
					network := &memoryNetwork{}
					follower := startScriptedVoter(t, network.join("voter-2"))
					trans, err := openTransport(Config{SelfID: "n1", BindAddr: "voter-1", StreamLayer: network.join("voter-1")})
					if err != nil {
						t.Fatal(err)
					}
					held := &heldReader{}
					r := startLeader(t, wrap(trans, held), "voter-1", "voter-2")
					t.Cleanup(held.release)
					last.answerTo(t, r, follower, held)
				})
			})
		}
	}
}

// lastAnswer is an answer after which Raft stops reading.
type lastAnswer struct {
	change  func(*hraft.AppendEntriesResponse)
	applied error // what becomes of the entry that is answered so
}

func (last lastAnswer) answerTo(t *testing.T, r *hraft.Raft, follower *scriptedVoter, held *heldReader) {
	t.Helper()
	wait.Until(t, time.Minute, "a leader with a pipeline", func() bool { return held.count() == 1 })
	term := r.CurrentTerm()

	held.gate.Close()
	follower.next.Store(&last.change)
	entry := r.Apply([]byte("entry"), 0)
	// A leader sends something at least every 100 ms, so after a second the
	// pipeline is full.
	time.Sleep(time.Second)
	if follower.next.Load() != nil {
		t.Fatal("the follower did not get the entry")
	}
	held.gate.Open()

	if err := within(time.Minute, entry.Error); !errors.Is(err, last.applied) {
		t.Errorf("the entry: %v, want %v", err, last.applied)
	}
	if last.applied == nil {
		if !wait.Poll(time.Minute, func() bool { return held.count() == 2 }) {
			t.Error("the leader did not open a new pipeline")
		}
		if now := r.CurrentTerm(); now != term {
			t.Errorf("term %d, want the leader to go on in term %d", now, term)
		}
	}
	if err := within(time.Minute, r.Shutdown().Error); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

// within returns what f returns, or an error when that takes longer than d.
func within(d time.Duration, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		return fmt.Errorf("no result after %s", d)
	}
}

// startLeader runs the only real node of a group of two on trans.
func startLeader(t *testing.T, trans networkTransport, self, peer hraft.ServerAddress) *hraft.Raft {
	t.Helper()
	conf := hraft.DefaultConfig()
	conf.LocalID, conf.LogOutput = "n1", t.Output()
	store := hraft.NewInmemStore()
	r, err := hraft.NewRaft(conf, &hraft.MockFSM{}, store, store, hraft.NewInmemSnapshotStore(), trans)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Shutdown().Error() })
	err = r.BootstrapCluster(hraft.Configuration{Servers: []hraft.Server{{ID: "n1", Address: self}, {ID: "n2", Address: peer}}}).Error()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// scriptedVoter is a voter the test plays. It votes for whoever asks and takes
// every entry.
type scriptedVoter struct {
	trans *hraft.NetworkTransport
	// next changes the answer to the next request with entries, once.
	next atomic.Pointer[func(*hraft.AppendEntriesResponse)]
}

func startScriptedVoter(t *testing.T, at hraft.StreamLayer) *scriptedVoter {
	t.Helper()
	v := &scriptedVoter{trans: hraft.NewNetworkTransport(greeting(at, Config{}), 1, time.Minute, io.Discard)}
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = v.trans.Close()
	})
	go func() {
		for {
			select {
			case rpc := <-v.trans.Consumer():
				rpc.Respond(v.answer(rpc.Command))
			case <-stop:
				return
			}
		}
	}()
	return v
}

func (v *scriptedVoter) answer(command any) (any, error) {
	switch req := command.(type) {
	case *hraft.RequestPreVoteRequest:
		return &hraft.RequestPreVoteResponse{Term: req.Term, Granted: true}, nil
	case *hraft.RequestVoteRequest:
		return &hraft.RequestVoteResponse{Term: req.Term, Granted: true}, nil
	case *hraft.TimeoutNowRequest:
		return &hraft.TimeoutNowResponse{}, nil
	case *hraft.AppendEntriesRequest:
		resp := &hraft.AppendEntriesResponse{Term: req.Term, Success: true}
		if len(req.Entries) > 0 {
			if change := v.next.Swap(nil); change != nil {
				(*change)(resp)
			}
		}
		return resp, nil
	default:
		return nil, fmt.Errorf("a voter does not know %T", command)
	}
}

// heldReader is a transport that holds Raft's reader at the answer after which
// it returns, while the gate is closed.
type heldReader struct {
	networkTransport
	gate hold.Gate

	mu        sync.Mutex
	pipelines []hraft.AppendPipeline
}

func (h *heldReader) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pipelines)
}

// release frees whoever is held or stuck, so that a test that fails ends.
func (h *heldReader) release() {
	h.mu.Lock()
	pipelines := slices.Clone(h.pipelines)
	h.mu.Unlock()
	h.gate.Open()
	for _, p := range pipelines {
		_ = p.Close()
	}
}

func (h *heldReader) AppendEntriesPipeline(id hraft.ServerID, target hraft.ServerAddress) (hraft.AppendPipeline, error) {
	inner, err := h.networkTransport.AppendEntriesPipeline(id, target)
	if err != nil {
		return nil, err
	}
	p := &heldPipeline{AppendPipeline: inner, answers: make(chan hraft.AppendFuture), closed: make(chan struct{})}
	h.mu.Lock()
	h.pipelines = append(h.pipelines, p)
	h.mu.Unlock()
	go func() {
		for {
			select {
			case answer := <-inner.Consumer():
				select {
				case p.answers <- heldAnswer{answer, &h.gate}:
				case <-p.closed:
					return
				}
			case <-p.closed:
				return
			}
		}
	}()
	return p, nil
}

type heldPipeline struct {
	hraft.AppendPipeline
	answers chan hraft.AppendFuture
	closed  chan struct{}
	once    sync.Once
}

func (p *heldPipeline) Consumer() <-chan hraft.AppendFuture { return p.answers }

func (p *heldPipeline) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.AppendPipeline.Close()
}

type heldAnswer struct {
	hraft.AppendFuture
	gate *hold.Gate
}

func (a heldAnswer) Response() *hraft.AppendEntriesResponse {
	if resp := a.AppendFuture.Response(); resp.Success && resp.Term == a.Request().Term {
		return resp
	}
	a.gate.Wait()
	return a.AppendFuture.Response()
}

// innerPipeline is a pipeline the test answers.
type innerPipeline struct {
	hraft.AppendPipeline
	answers chan hraft.AppendFuture
	closes  atomic.Int32
}

func (p *innerPipeline) Consumer() <-chan hraft.AppendFuture { return p.answers }

func (p *innerPipeline) Close() error {
	p.closes.Add(1)
	return io.ErrClosedPipe
}

type answerInTerm3 struct {
	hraft.AppendFuture
	resp hraft.AppendEntriesResponse
}

func (a *answerInTerm3) Request() *hraft.AppendEntriesRequest {
	return &hraft.AppendEntriesRequest{Term: 3}
}
func (a *answerInTerm3) Response() *hraft.AppendEntriesResponse { return &a.resp }

func TestAPipelineClosesItselfAfterTheLastAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		resp hraft.AppendEntriesResponse
		last bool
	}{
		"taken":        {hraft.AppendEntriesResponse{Term: 3, Success: true}, false},
		"refused":      {hraft.AppendEntriesResponse{Term: 3}, true},
		"a newer term": {hraft.AppendEntriesResponse{Term: 4, Success: true}, true},
		"timed out":    {hraft.AppendEntriesResponse{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inner := &innerPipeline{answers: make(chan hraft.AppendFuture)}
				p := newPipeline(inner)
				defer func() { _ = p.Close() }()

				answer := &answerInTerm3{resp: tc.resp}
				inner.answers <- answer
				synctest.Wait()
				if inner.closes.Load() != 0 {
					t.Fatal("closed before Raft has the answer")
				}
				if got := <-p.Consumer(); got != hraft.AppendFuture(answer) {
					t.Fatalf("Raft got %v, want the answer as it came", got)
				}
				synctest.Wait()
				if closed := inner.closes.Load() == 1; closed != tc.last {
					t.Fatalf("closed %t, want %t", closed, tc.last)
				}
			})
		})
	}
}

// The end of a bubble fails the test when a goroutine is left in it.
func TestClosingAPipelineEndsItsGoroutine(t *testing.T) {
	for name, waiting := range map[string]bool{"no answer": false, "an answer nobody takes": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inner := &innerPipeline{answers: make(chan hraft.AppendFuture)}
				p := newPipeline(inner)
				if waiting {
					inner.answers <- &answerInTerm3{resp: hraft.AppendEntriesResponse{Term: 3, Success: true}}
				}
				synctest.Wait()
				for range 2 {
					if err := p.Close(); !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("close: %v, want the error of the transport", err)
					}
				}
				if n := inner.closes.Load(); n != 1 {
					t.Fatalf("the transport's pipeline was closed %d times", n)
				}
			})
		})
	}
}

// However a node opens its transport, Raft gets our pipelines from it, and no
// heartbeat after it is closed.
func TestEveryTransportOpensOurPipelines(t *testing.T) {
	network := &memoryNetwork{}
	security := newSecurity(t, pki.NewCA(t, "cluster"), io.Discard)
	for name, cfg := range map[string]Config{
		"own listener":             {SelfID: "n1", BindAddr: "127.0.0.1:0"},
		"own listener, TLS":        {SelfID: "n1", BindAddr: "127.0.0.1:0", Security: security},
		"shared listener":          {SelfID: "n1", StreamLayer: network.join("shared")},
		"own listener, dialing":    {SelfID: "n1", BindAddr: "127.0.0.1:0", PeerDialAddrs: map[string]string{"n2": "127.0.0.1:1"}},
		"shared listener, dialing": {SelfID: "n1", StreamLayer: network.join("dialing"), PeerDialAddrs: map[string]string{"n2": "nowhere"}},
	} {
		t.Run(name, func(t *testing.T) {
			trans, err := openTransport(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = trans.Close() }()
			if _, ours := trans.(*heartbeatTransport); !ours {
				t.Fatalf("the transport is a %T", trans)
			}
			p, err := trans.AppendEntriesPipeline("n1", trans.LocalAddr()) // to itself
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			if _, ours := p.(*pipeline); !ours {
				t.Fatalf("the pipeline is a %T", p)
			}
		})
	}
}
