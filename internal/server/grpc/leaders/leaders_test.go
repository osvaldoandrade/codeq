package leaders

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/peerversion"
)

const (
	self  = "node-1"
	other = "node-2"
	third = "node-3"
)

// group is a Raft group whose leader the test names, as this node knows it.
type group struct {
	leader atomic.Value
	// winsWhenAsked makes this node the leader at the moment somebody asks who
	// leads, once.
	winsWhenAsked atomic.Bool
}

func ledBy(id string) *group {
	g := &group{}
	g.leader.Store(id)
	return g
}

func (g *group) IsLeader() bool { return g.leader.Load() == self }

func (g *group) LeaderInfo() (id, addr string) {
	if g.winsWhenAsked.CompareAndSwap(true, false) {
		g.leader.Store(self)
	}
	id, _ = g.leader.Load().(string)
	return id, ""
}

// addresses answers for every node, and counts how often it was asked.
type addresses struct {
	asked atomic.Int64
	takes time.Duration
	fails atomic.Bool
}

var errUnreachable = errors.New("connection refused")

func (a *addresses) ask(ctx context.Context, node string) (peerversion.Streams, error) {
	a.asked.Add(1)
	select {
	case <-ctx.Done():
		return peerversion.Streams{}, ctx.Err()
	case <-time.After(a.takes):
	}
	if a.fails.Load() {
		return peerversion.Streams{}, errUnreachable
	}
	return peerversion.Streams{Worker: node + ":9091", Producer: node + ":9092"}, nil
}

// node is a node whose watch runs, in virtual time.
type node struct {
	*Watch
	t     *testing.T
	peers *addresses
	log   *bytes.Buffer
}

// watched runs test with a node that has these groups.
func watched(t *testing.T, test func(n node), groups ...*group) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		n := node{t: t, peers: &addresses{}, log: &bytes.Buffer{}}
		all := make([]Group, len(groups))
		for i, g := range groups {
			all[i] = g
		}
		n.Watch = NewWatch(all, n.peers.ask, slog.New(slog.NewTextHandler(n.log, nil)))
		ctx, stop := context.WithCancel(t.Context())
		var running sync.WaitGroup
		running.Go(func() { n.Run(ctx) })
		test(n)
		stop()
		running.Wait()
	})
}

func isOver(over <-chan struct{}) bool {
	select {
	case <-over:
		return true
	default:
		return false
	}
}

// serve opens a stream on a node that has to serve it.
func (n node) serve() <-chan struct{} {
	n.t.Helper()
	over, ok := n.Workers().Serves()
	if !ok || over.Err() != nil {
		n.t.Fatalf("a node that leads a shard: over %v, ok %v", over, ok)
	}
	return over.Done()
}

func TestANodeWithoutRaftServesEveryStream(t *testing.T) {
	var none *Watch
	for name, guide := range map[string]*Guide{"workers": none.Workers(), "producers": none.Producers()} {
		if over, ok := guide.Serves(); over.Done() != nil || !ok || !guide.Leads() {
			t.Errorf("%s: over %v, ok %v, leads %v", name, over, ok, guide.Leads())
		}
		if leader, successor := guide.Leader(t.Context()), guide.Successor(t.Context()); leader != "" || successor != "" {
			t.Errorf("%s: the leader is at %q, and its successor at %q", name, leader, successor)
		}
	}
}

func TestOnlyANodeThatLeadsAShardServes(t *testing.T) {
	for name, tc := range map[string]struct {
		leaders []string
		serves  bool
	}{
		"it leads the only shard": {[]string{self}, true},
		"it leads one of three":   {[]string{other, third, self}, true},
		"it leads none":           {[]string{other, third}, false},
		"nobody leads":            {[]string{""}, false},
	} {
		t.Run(name, func(t *testing.T) {
			groups := make([]*group, len(tc.leaders))
			for i, id := range tc.leaders {
				groups[i] = ledBy(id)
			}
			watched(t, func(n node) {
				for _, guide := range []*Guide{n.Workers(), n.Producers()} {
					if leads := guide.Leads(); leads != tc.serves {
						n.t.Errorf("Leads = %v, want %v", leads, tc.serves)
					}
					if _, ok := guide.Serves(); ok != tc.serves {
						n.t.Errorf("Serves = %v, want %v", ok, tc.serves)
					}
				}
			}, groups...)
		})
	}
}

// TestStreamsEndWhenAnotherNodeLeads: the last shard has to be gone, and the new leader
// known. Until then the streams stay, because this node may win the election again.
func TestStreamsEndWhenAnotherNodeLeads(t *testing.T) {
	first, second := ledBy(self), ledBy(self)
	watched(t, func(n node) {
		over := n.serve()
		first.leader.Store(other)
		time.Sleep(time.Hour)
		if isOver(over) {
			n.t.Fatal("the streams of a node that still leads a shard have ended")
		}
		second.leader.Store("")
		first.leader.Store("")
		time.Sleep(patience / 2)
		if isOver(over) {
			n.t.Fatal("the streams have ended while nobody led")
		}
		second.leader.Store(third)
		time.Sleep(interval)
		synctest.Wait()
		if !isOver(over) {
			n.t.Fatal("another node leads, and the streams go on")
		}
		if lines := strings.Count(n.log.String(), "event=codeq_streams_not_leader"); lines != 1 || !strings.Contains(n.log.String(), "leader="+third) {
			n.t.Errorf("log %q, want one line that names %s", n.log, third)
		}
	}, first, second)
}

// TestStreamsOutliveAnElectionThatTheirNodeWins: also one after another, each of which
// has the whole time.
func TestStreamsOutliveAnElectionThatTheirNodeWins(t *testing.T) {
	shard := ledBy(self)
	watched(t, func(n node) {
		over := n.serve()
		for range 3 {
			shard.leader.Store("")
			time.Sleep(patience - 2*interval)
			shard.leader.Store(self)
			time.Sleep(2 * interval)
		}
		synctest.Wait()
		if isOver(over) || n.log.Len() > 0 {
			n.t.Errorf("the streams have ended; log %q", n.log)
		}
	}, shard)
}

// TestStreamsOutliveAnElectionWonBetweenTwoLooks: the watch asks a group whether the
// node leads it, and then who does. A node that wins in between is named by the second
// answer and not by the first, and it is no other node.
func TestStreamsOutliveAnElectionWonBetweenTwoLooks(t *testing.T) {
	shard := ledBy(self)
	watched(t, func(n node) {
		over := n.serve()
		shard.leader.Store("")
		shard.winsWhenAsked.Store(true)
		time.Sleep(2 * interval)
		synctest.Wait()
		if isOver(over) || n.log.Len() > 0 {
			n.t.Errorf("the streams have ended; log %q", n.log)
		}
		if shard.winsWhenAsked.Load() {
			n.t.Error("nobody asked who leads: the test proves nothing")
		}
	}, shard)
}

// TestStreamsEndWhenNobodyBecomesTheLeader: the node may be the one that is cut off.
func TestStreamsEndWhenNobodyBecomesTheLeader(t *testing.T) {
	shard := ledBy(self)
	watched(t, func(n node) {
		over := n.serve()
		shard.leader.Store("")
		lost := time.Now()
		<-over
		if took := time.Since(lost); took < patience || took > patience+2*interval {
			n.t.Errorf("the streams ended after %s, want about %s", took, patience)
		}
		if addr := n.Workers().Leader(n.t.Context()); addr != "" || n.peers.asked.Load() != 0 {
			n.t.Errorf("nobody leads, and the address is %q after %d questions", addr, n.peers.asked.Load())
		}
	}, shard)
}

// TestANodeThatLeadsAgainServesNewStreams: also in the moment before the watch has seen
// it. The end of the streams from before is not theirs.
func TestANodeThatLeadsAgainServesNewStreams(t *testing.T) {
	shard := ledBy(self)
	watched(t, func(n node) {
		before := n.serve()
		shard.leader.Store(other)
		<-before
		shard.leader.Store(self)
		after := n.serve()
		time.Sleep(time.Hour)
		if isOver(after) {
			n.t.Fatal("a stream was ended for a leadership that was lost before it began")
		}
		shard.leader.Store(other)
		<-after
	}, shard)
}

// TestAFollowerHasNothingToEnd: it never served, so its log says nothing.
func TestAFollowerHasNothingToEnd(t *testing.T) {
	watched(t, func(n node) {
		time.Sleep(time.Hour)
		if n.log.Len() > 0 {
			n.t.Errorf("log %q", n.log)
		}
	}, ledBy(other))
}

func TestTheAddressIsThatOfTheLeaderForTheKindOfStream(t *testing.T) {
	first, second := ledBy(""), ledBy(third)
	watched(t, func(n node) {
		if worker, producer := n.Workers().Leader(n.t.Context()), n.Producers().Leader(n.t.Context()); worker != third+":9091" || producer != third+":9092" {
			n.t.Errorf("the leader of the second shard is at %q for workers and %q for producers", worker, producer)
		}
		first.leader.Store(other) // the first shard counts, also right after a change
		if worker := n.Workers().Leader(n.t.Context()); worker != other+":9091" {
			n.t.Errorf("the leader of the first shard is at %q", worker)
		}
	}, first, second)
}

// TestANodeThatStillLeadsNamesNoSuccessor: it would name itself, to the clients that it
// sends away.
func TestANodeThatStillLeadsNamesNoSuccessor(t *testing.T) {
	first, second := ledBy(other), ledBy(self)
	watched(t, func(n node) {
		if addr := n.Workers().Successor(n.t.Context()); addr != "" || n.peers.asked.Load() != 0 {
			n.t.Errorf("a node that leads the second shard sends its clients to %q, after %d questions", addr, n.peers.asked.Load())
		}
		second.leader.Store(other)
		if addr := n.Workers().Successor(n.t.Context()); addr != other+":9091" {
			n.t.Errorf("a node that leads nothing sends its clients to %q", addr)
		}
	}, first, second)
}

// TestManyStreamsAskTheLeaderOnce: all streams of a node end at the same moment, and the
// first of them may go away while it asks.
func TestManyStreamsAskTheLeaderOnce(t *testing.T) {
	watched(t, func(n node) {
		n.peers.takes = askTimeout / 2
		gone, leave := context.WithCancel(n.t.Context())
		var streams sync.WaitGroup
		for i := range 100 {
			streams.Go(func() {
				ctx := n.t.Context()
				if i == 0 {
					ctx = gone
				}
				time.Sleep(time.Duration(min(i, 1)) * time.Millisecond) // the one that leaves asks first
				if addr := n.Workers().Leader(ctx); addr != other+":9091" {
					n.t.Errorf("stream %d: %q", i, addr)
				}
			})
		}
		time.Sleep(askTimeout / 4)
		leave()
		streams.Wait()
		if asked := n.peers.asked.Load(); asked != 1 {
			n.t.Errorf("the leader was asked %d times", asked)
		}
		// It may have come back with other settings.
		time.Sleep(keepAnswer)
		n.Producers().Leader(n.t.Context())
		if asked := n.peers.asked.Load(); asked != 2 {
			n.t.Errorf("the leader was asked %d times, want again after %s", asked, keepAnswer)
		}
	}, ledBy(other))
}

// TestAClientThatHasGoneDoesNotWaitForTheAnswer: nobody reads what it would be told, and
// its stream ends at once, while another one asks the leader.
func TestAClientThatHasGoneDoesNotWaitForTheAnswer(t *testing.T) {
	watched(t, func(n node) {
		n.peers.takes = askTimeout / 2
		var asks sync.WaitGroup
		asks.Go(func() { n.Workers().Leader(n.t.Context()) })
		synctest.Wait()
		gone, leave := context.WithCancel(n.t.Context())
		leave()
		began := time.Now()
		if addr := n.Workers().Leader(gone); addr != "" || time.Since(began) != 0 {
			n.t.Errorf("after %s the address is %q, want none and at once", time.Since(began), addr)
		}
		asks.Wait()
		if asked := n.peers.asked.Load(); asked != 1 {
			n.t.Errorf("the leader was asked %d times", asked)
		}
	}, ledBy(other))
}

// TestALeaderThatDoesNotAnswerHoldsNobodyUp: the clients are sent away without an
// address, and the log says so once.
func TestALeaderThatDoesNotAnswerHoldsNobodyUp(t *testing.T) {
	watched(t, func(n node) {
		n.peers.takes = time.Hour
		began := time.Now()
		for range 50 {
			if addr := n.Workers().Leader(n.t.Context()); addr != "" {
				n.t.Fatalf("the address is %q", addr)
			}
		}
		if took, asked := time.Since(began), n.peers.asked.Load(); took != askTimeout || asked != 1 {
			n.t.Errorf("50 streams in a row took %s and asked %d times, want %s and once", took, asked, askTimeout)
		}
		n.peers.takes = 0
		n.peers.fails.Store(true)
		for range 5 {
			time.Sleep(keepFailure)
			n.Workers().Leader(n.t.Context())
		}
		if lines := strings.Count(n.log.String(), "event=codeq_streams_leader_address"); lines != 1 {
			n.t.Errorf("%d lines in the log, want one: %s", lines, n.log)
		}
		n.peers.fails.Store(false)
		time.Sleep(keepFailure)
		if addr := n.Workers().Leader(n.t.Context()); addr != other+":9091" {
			n.t.Errorf("the leader answers again, and the address is %q", addr)
		}
	}, ledBy(other))
}
