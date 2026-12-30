package clusterrecord

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	nodeB      = "node-b"
	nodeC      = "node-c"
	ownID      = "cluster-a"
	generated  = "generated-id"
	retry      = time.Minute
	unanswered = "connection refused"
)

// fakeCluster is a cluster of three as its leader sees it: the group, the
// answers of the members and the replicated record in one.
type fakeCluster struct {
	mu       sync.Mutex
	leader   bool
	peers    []string
	peersErr error
	reports  map[string]clusterid.Report
	asked    map[string]int
	writes   int
	writeErr error
	self     clusterid.Report
}

func (c *fakeCluster) IsLeader() bool { return c.leader }

func (c *fakeCluster) Peers() ([]string, error) { return c.peers, c.peersErr }

func (c *fakeCluster) Report(ctx context.Context, member string) (clusterid.Report, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		return clusterid.Report{}, errors.New("a member is asked without a time limit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked[member]++
	report, ok := c.reports[member]
	if !ok {
		return clusterid.Report{}, errors.New(unanswered)
	}
	return report, nil
}

// Write takes the record over at once, as a node does when the record it
// replicated is applied.
func (c *fakeCluster) Write(ctx context.Context, newID string) error {
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("a write without a time limit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	if c.writeErr != nil {
		return c.writeErr
	}
	c.self.Formed, c.self.ClusterID = true, newID
	return nil
}

func (c *fakeCluster) report() clusterid.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self
}

type fixture struct {
	*fakeCluster
	writer *Writer
	now    time.Time
	log    bytes.Buffer
}

// newFixture is a leader of a cluster without a record, with two peers that
// hold something of it.
func newFixture() *fixture {
	f := &fixture{fakeCluster: &fakeCluster{
		leader: true, peers: []string{nodeB, nodeC}, asked: map[string]int{},
		reports: map[string]clusterid.Report{nodeB: {NodeID: nodeB}, nodeC: {NodeID: nodeC}},
	}, now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	f.writer = NewWriter(f.report, f, f, f, Options{
		Retry: retry, NewID: func() string { return generated }, Now: func() time.Time { return f.now },
		Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	})
	return f
}

// round lets the retry interval pass and looks once.
func (f *fixture) round() {
	f.now = f.now.Add(retry)
	f.writer.look(context.Background())
}

func (f *fixture) formed() bool { return f.report().Formed }

func TestTheRecordIsWrittenOnceEveryMemberHasAnswered(t *testing.T) {
	f := newFixture()
	delete(f.reports, nodeB)
	delete(f.reports, nodeC)
	f.round()
	if f.formed() || f.writes != 0 {
		t.Fatal("the record was written while no member had answered")
	}
	f.reports[nodeC] = clusterid.Report{NodeID: nodeC}
	f.round()
	if f.formed() {
		t.Fatal("the record was written while one member had not answered")
	}
	f.reports[nodeB] = clusterid.Report{NodeID: nodeB}
	f.round()
	if !f.formed() || f.report().ClusterID != generated || f.writes != 1 {
		t.Fatalf("%+v after %d writes, want a record under a new ID", f.report(), f.writes)
	}
	// Nothing is left to write: the members are left alone.
	asked := f.asked[nodeB]
	f.round()
	if f.asked[nodeB] != asked || f.writes != 1 {
		t.Fatal("a cluster with its record still asks its members")
	}
}

func TestWhatHoldsTheRecordBack(t *testing.T) {
	cases := map[string]struct {
		change func(f *fixture)
		reason string
	}{
		"a member that cannot be reached": {func(f *fixture) { delete(f.reports, nodeC) }, nodeC + " did not say who it is: " + unanswered},
		"a member that may not know yet whether it is new": {func(f *fixture) {
			empty := true
			f.reports[nodeC] = clusterid.Report{NodeID: nodeC, Empty: &empty}
		}, nodeC + " holds nothing of the cluster yet"},
		"a member of another cluster": {func(f *fixture) {
			f.self.ClusterID = ownID
			f.reports[nodeC] = clusterid.Report{NodeID: nodeC, ClusterID: "cluster-z"}
		}, nodeC + " belongs to another cluster, cluster-z"},
		"two members of different clusters": {func(f *fixture) {
			f.reports[nodeB] = clusterid.Report{NodeID: nodeB, ClusterID: ownID}
			f.reports[nodeC] = clusterid.Report{NodeID: nodeC, ClusterID: "cluster-z"}
		}, nodeC + " belongs to another cluster, cluster-z"},
		"a configuration that cannot be read": {func(f *fixture) { f.peersErr = errors.New("raft is shut down") }, "raft is shut down"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			tc.change(f)
			f.round()
			if f.formed() || f.writes != 0 {
				t.Fatal("the record was written")
			}
			if !strings.Contains(f.log.String(), tc.reason) {
				t.Fatalf("the log does not say %q:\n%s", tc.reason, f.log.String())
			}
		})
	}
}

// A member that holds something says so, and does not hold the record back.
func TestAMemberThatHoldsSomethingDoesNotHoldTheRecordBack(t *testing.T) {
	f, empty := newFixture(), false
	f.reports[nodeC] = clusterid.Report{NodeID: nodeC, Empty: &empty}
	f.round()
	if !f.formed() {
		t.Fatalf("the record was not written, log:\n%s", f.log.String())
	}
}

func TestOnlyTheLeaderWrites(t *testing.T) {
	f := newFixture()
	f.leader = false
	f.round()
	if f.formed() || len(f.asked) != 0 {
		t.Fatalf("a follower wrote the record after asking %v", f.asked)
	}
	// It asks as soon as it leads, whatever is left of the interval.
	f.leader = true
	f.writer.look(context.Background())
	if !f.formed() {
		t.Fatal("a new leader left the cluster without its record")
	}
}

func TestASingleVoterWritesAtOnce(t *testing.T) {
	f := newFixture()
	f.peers = nil
	f.writer.look(context.Background())
	if !f.formed() {
		t.Fatal("the record was not written")
	}
}

// turn is held by something else while busy.
type turn struct {
	busy  bool
	taken int
}

func (t *turn) Try() bool {
	if !t.busy {
		t.taken++
	}
	return !t.busy
}

func (t *turn) End() { t.taken-- }

// A member that is being added was accepted by the cluster as it is, so the
// record waits until the change has ended. Then the members are asked at once.
func TestTheRecordWaitsWhileTheMembersChange(t *testing.T) {
	f, change := newFixture(), &turn{busy: true}
	f.writer.opts.Turn = change
	f.round()
	if f.formed() || f.asked[nodeB] != 0 {
		t.Fatalf("the record was written during a change, after asking %v", f.asked)
	}
	change.busy = false
	f.writer.look(context.Background())
	if !f.formed() || change.taken != 0 {
		t.Fatalf("formed %t after the change, the turn is taken %d times", f.formed(), change.taken)
	}
}

// Members are asked once per retry interval, not every time the writer looks.
func TestMembersAreNotAskedMoreOftenThanTheInterval(t *testing.T) {
	f := newFixture()
	delete(f.reports, nodeC)
	f.round()
	for range 10 {
		f.now = f.now.Add(retry / 20)
		f.writer.look(context.Background())
	}
	if f.asked[nodeC] != 1 {
		t.Fatalf("asked %d times within one interval", f.asked[nodeC])
	}
	f.round()
	if f.asked[nodeC] != 2 {
		t.Fatalf("asked %d times after the interval, want 2", f.asked[nodeC])
	}
}

func TestTheReasonIsLoggedWhenItChangesAndNowAndThen(t *testing.T) {
	f, empty := newFixture(), true
	delete(f.reports, nodeC)
	lines := func() int { return strings.Count(f.log.String(), "cannot get its record yet") }
	f.round()
	f.round()
	if lines() != 1 {
		t.Fatalf("one reason was logged %d times", lines())
	}
	f.reports[nodeC] = clusterid.Report{NodeID: nodeC, Empty: &empty}
	f.round()
	if lines() != 2 {
		t.Fatalf("a new reason was not logged:\n%s", f.log.String())
	}
	f.now = f.now.Add(repeatAfter)
	f.round()
	if lines() != 3 {
		t.Fatalf("the reason was not repeated after %s:\n%s", repeatAfter, f.log.String())
	}
}

// A write that fails changes nothing and is tried again.
func TestAFailedWriteIsTriedAgain(t *testing.T) {
	f := newFixture()
	f.writeErr = errors.New("no quorum")
	f.round()
	if f.formed() || !strings.Contains(f.log.String(), "no quorum") {
		t.Fatalf("formed %t, log:\n%s", f.formed(), f.log.String())
	}
	f.writeErr = nil
	f.round()
	if !f.formed() {
		t.Fatal("the record was not written in the next round")
	}
}

// Losing the leadership during a write is ordinary: the next leader goes on.
func TestAWriteThatLosesTheLeadershipIsNotLogged(t *testing.T) {
	f := newFixture()
	f.writer.store = writeFunc(func() error {
		f.leader = false
		return errors.New("not leader")
	})
	f.round()
	if f.log.Len() != 0 {
		t.Fatalf("log:\n%s", f.log.String())
	}
}

type writeFunc func() error

func (f writeFunc) Write(context.Context, string) error { return f() }

// A cluster without a record keeps the ID that its leader's data directory
// names, or that of another member: a new one would make that node a stranger.
func TestTheRecordKeepsTheIDAMemberKnows(t *testing.T) {
	for name, set := range map[string]func(f *fixture){
		"the leader":   func(f *fixture) { f.self.ClusterID = ownID },
		"one follower": func(f *fixture) { f.reports[nodeC] = clusterid.Report{NodeID: nodeC, ClusterID: ownID} },
		"all followers": func(f *fixture) {
			f.reports[nodeB] = clusterid.Report{NodeID: nodeB, ClusterID: ownID}
			f.reports[nodeC] = clusterid.Report{NodeID: nodeC, ClusterID: ownID}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			set(f)
			f.round()
			if !f.formed() || f.report().ClusterID != ownID {
				t.Fatalf("%+v, want a record under the ID %s", f.report(), ownID)
			}
		})
	}
}

func TestRunWritesInTheBackgroundUntilItsContextEnds(t *testing.T) {
	f := newFixture()
	// The defaults: a real clock, a random ID, the process logger.
	w := NewWriter(f.report, f, f, f, Options{Look: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	wait.Until(t, wait.DefaultTimeout, "the record to be written", f.formed)
	cancel()
	<-done
	if id := f.report().ClusterID; id == "" || id == generated {
		t.Fatalf("cluster ID = %q, want a random one", id)
	}
	if d := NewWriter(f.report, f, f, f, Options{}).opts; d.Look != defaultLook || d.Retry != defaultRetry {
		t.Fatalf("default options = %+v", d)
	}
}
