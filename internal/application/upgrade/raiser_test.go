package upgrade

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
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
	reports  map[string]clusterversion.Report
	asked    map[string]int
	raises   int
	raiseErr error
	self     clusterversion.Report
}

func (c *fakeCluster) IsLeader() bool { return c.leader }

func (c *fakeCluster) Peers() ([]string, error) { return c.peers, c.peersErr }

func (c *fakeCluster) Report(ctx context.Context, member string) (clusterversion.Report, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		return clusterversion.Report{}, errors.New("a member is asked without a time limit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked[member]++
	report, ok := c.reports[member]
	if !ok {
		return clusterversion.Report{}, errors.New(unanswered)
	}
	return report, nil
}

// Raise takes the version over at once, as a node does when the record it
// replicated is applied.
func (c *fakeCluster) Raise(ctx context.Context, to clusterversion.Version, newID string) error {
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("a raise without a time limit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raises++
	if c.raiseErr != nil {
		return c.raiseErr
	}
	c.self.Current = to
	c.self.ClusterID = newID
	return nil
}

func (c *fakeCluster) report() clusterversion.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self
}

type fixture struct {
	*fakeCluster
	raiser *Raiser
	now    time.Time
	log    bytes.Buffer
}

// newFixture is a leader whose build supports version 3, with two peers that
// run the same build.
func newFixture() *fixture {
	f := &fixture{fakeCluster: &fakeCluster{
		leader: true, peers: []string{nodeB, nodeC}, asked: map[string]int{},
		reports: map[string]clusterversion.Report{nodeB: {Max: 3}, nodeC: {Max: 3}},
		self:    clusterversion.Report{Max: 3},
	}, now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	f.raiser = NewRaiser(f.report, f, f, f, Options{
		Retry: retry, NewID: func() string { return generated }, Now: func() time.Time { return f.now },
		Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	})
	return f
}

// round lets the retry interval pass and looks once.
func (f *fixture) round() {
	f.now = f.now.Add(retry)
	f.raiser.look(context.Background())
}

func (f *fixture) version() clusterversion.Version { return f.report().Current }

func pinned(v clusterversion.Version) *clusterversion.Version { return &v }

func TestTheVersionRisesOnceEveryMemberSupportsIt(t *testing.T) {
	f := newFixture()
	// One new node and two of the previous release: one answers without a
	// range, as v0.6.0 does, and the other has no /version at all.
	f.reports = map[string]clusterversion.Report{nodeB: {}}
	f.round()
	if f.version() != 0 || f.raises != 0 {
		t.Fatalf("raised to %d with two old members", f.version())
	}
	f.reports[nodeC] = clusterversion.Report{Max: 3}
	f.round()
	if f.version() != 0 {
		t.Fatalf("raised to %d with one old member", f.version())
	}
	f.reports[nodeB] = clusterversion.Report{Max: 3}
	f.round()
	if f.version() != 3 || f.report().ClusterID != generated || f.raises != 1 {
		t.Fatalf("%+v after %d raises, want version 3 under a new ID", f.report(), f.raises)
	}
	// Nothing is left to raise: the members are left alone.
	asked := f.asked[nodeB]
	f.round()
	if f.asked[nodeB] != asked || f.raises != 1 {
		t.Fatal("a cluster at the newest version still asks its members")
	}
}

func TestTheVersionRisesToWhatTheOldestMemberSupports(t *testing.T) {
	f := newFixture()
	f.self.Current, f.self.ClusterID = 1, ownID
	f.reports[nodeB] = clusterversion.Report{Max: 2, ClusterID: ownID}
	f.round()
	if f.version() != 2 || f.report().ClusterID != ownID {
		t.Fatalf("%+v, want version 2 of the same cluster", f.report())
	}
	f.round()
	if f.version() != 2 || !strings.Contains(f.log.String(), nodeB+" runs a build that supports cluster version 2 at most") {
		t.Fatalf("version %d, log:\n%s", f.version(), f.log.String())
	}
}

// Its cluster is above version 0, so a member that is empty has lost its data. An
// operator needs a later version to replace it.
func TestTheVersionRisesPastAMemberThatLostItsData(t *testing.T) {
	f, empty := newFixture(), true
	f.self.Current, f.self.ClusterID = 2, ownID
	f.reports[nodeC] = clusterversion.Report{Max: 3, Empty: &empty}
	f.round()
	if f.version() != 3 {
		t.Fatalf("version %d, want 3, log:\n%s", f.version(), f.log.String())
	}
}

func TestWhatHoldsTheVersionBack(t *testing.T) {
	cases := map[string]struct {
		change func(f *fixture)
		reason string
	}{
		"a member that cannot be reached":  {func(f *fixture) { delete(f.reports, nodeC) }, nodeC + " did not report its build: " + unanswered},
		"a member of the previous release": {func(f *fixture) { f.reports[nodeC] = clusterversion.Report{} }, "supports cluster version 0 at most"},
		"a pin on another member": {func(f *fixture) {
			f.reports[nodeC] = clusterversion.Report{Max: 3, Pin: pinned(0)}
		}, nodeC + " sets raft.maxClusterVersion to 0"},
		"a member that may not know yet whether it is new": {func(f *fixture) {
			empty := true
			f.reports[nodeC] = clusterversion.Report{Max: 3, Empty: &empty}
		}, nodeC + " holds nothing of the cluster yet"},
		"a member of another cluster": {func(f *fixture) {
			f.self.ClusterID = ownID
			f.reports[nodeC] = clusterversion.Report{Max: 3, ClusterID: "cluster-z"}
		}, nodeC + " belongs to another cluster, cluster-z"},
		"two members of different clusters": {func(f *fixture) {
			f.reports[nodeB] = clusterversion.Report{Max: 3, ClusterID: ownID}
			f.reports[nodeC] = clusterversion.Report{Max: 3, ClusterID: "cluster-z"}
		}, nodeC + " belongs to another cluster, cluster-z"},
		"a configuration that cannot be read": {func(f *fixture) { f.peersErr = errors.New("raft is shut down") }, "raft is shut down"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			tc.change(f)
			f.round()
			if f.version() != 0 || f.raises != 0 {
				t.Fatalf("raised to %d", f.version())
			}
			if !strings.Contains(f.log.String(), tc.reason) {
				t.Fatalf("the log does not say %q:\n%s", tc.reason, f.log.String())
			}
		})
	}
}

func TestThisNodesPinHoldsTheVersion(t *testing.T) {
	f := newFixture()
	f.self.Pin = pinned(0)
	f.round()
	if f.version() != 0 || len(f.asked) != 0 {
		t.Fatalf("pinned at 0: version %d, members asked %v", f.version(), f.asked)
	}
	f.self.Pin = pinned(2)
	f.round()
	if f.version() != 2 {
		t.Fatalf("pinned at 2: version %d", f.version())
	}
	f.self.Pin = nil
	f.round()
	if f.version() != 3 {
		t.Fatalf("without a pin: version %d", f.version())
	}
}

func TestOnlyTheLeaderRaises(t *testing.T) {
	f := newFixture()
	f.leader = false
	f.round()
	if f.version() != 0 || len(f.asked) != 0 {
		t.Fatalf("a follower raised to %d after asking %v", f.version(), f.asked)
	}
	// It asks as soon as it leads, whatever is left of the interval.
	f.leader = true
	f.raiser.look(context.Background())
	if f.version() != 3 {
		t.Fatalf("a new leader left the version at %d", f.version())
	}
}

func TestASingleVoterRaisesAtOnce(t *testing.T) {
	f := newFixture()
	f.peers = nil
	f.raiser.look(context.Background())
	if f.version() != 3 {
		t.Fatalf("version = %d, want 3", f.version())
	}
}

// Members are asked once per retry interval, not every time the raiser looks.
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

// A member that is being added was accepted for the version the cluster is at,
// so that stays until the change has ended. Then the members are asked at once.
func TestTheVersionStaysWhileTheMembersChange(t *testing.T) {
	f, change := newFixture(), &turn{busy: true}
	f.raiser.opts.Turn = change
	f.round()
	if f.version() != 0 || f.asked[nodeB] != 0 {
		t.Fatalf("raised to %d during a change, after asking %v", f.version(), f.asked)
	}
	change.busy = false
	f.raiser.look(context.Background())
	if f.version() != 3 || change.taken != 0 {
		t.Fatalf("version %d after the change, the turn is taken %d times", f.version(), change.taken)
	}
}

func TestMembersAreNotAskedMoreOftenThanTheInterval(t *testing.T) {
	f := newFixture()
	delete(f.reports, nodeC)
	f.round()
	for range 10 {
		f.now = f.now.Add(retry / 20)
		f.raiser.look(context.Background())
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
	f := newFixture()
	delete(f.reports, nodeC)
	lines := func() int { return strings.Count(f.log.String(), "cannot rise yet") }
	f.round()
	f.round()
	if lines() != 1 {
		t.Fatalf("one reason was logged %d times", lines())
	}
	f.reports[nodeC] = clusterversion.Report{}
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

// A raise that fails changes nothing and is tried again.
func TestAFailedRaiseIsTriedAgain(t *testing.T) {
	f := newFixture()
	f.raiseErr = errors.New("no quorum")
	f.round()
	if f.version() != 0 || !strings.Contains(f.log.String(), "no quorum") {
		t.Fatalf("version %d, log:\n%s", f.version(), f.log.String())
	}
	f.raiseErr = nil
	f.round()
	if f.version() != 3 {
		t.Fatalf("version = %d after the next round, want 3", f.version())
	}
}

// Losing the leadership during a raise is ordinary: the next leader goes on.
func TestARaiseThatLosesTheLeadershipIsNotLogged(t *testing.T) {
	f := newFixture()
	f.raiser.store = raiseFunc(func() error {
		f.leader = false
		return errors.New("not leader")
	})
	f.round()
	if f.log.Len() != 0 {
		t.Fatalf("log:\n%s", f.log.String())
	}
}

type raiseFunc func() error

func (f raiseFunc) Raise(context.Context, clusterversion.Version, string) error { return f() }

// A cluster without a record keeps the ID that its leader's data directory
// names, or that of another member: a new one would make that node a stranger.
func TestTheFirstRecordKeepsTheIDAMemberKnows(t *testing.T) {
	for name, set := range map[string]func(f *fixture){
		"the leader":   func(f *fixture) { f.self.ClusterID = ownID },
		"one follower": func(f *fixture) { f.reports[nodeC] = clusterversion.Report{Max: 3, ClusterID: ownID} },
		"all followers": func(f *fixture) {
			f.reports[nodeB] = clusterversion.Report{Max: 3, ClusterID: ownID}
			f.reports[nodeC] = clusterversion.Report{Max: 3, ClusterID: ownID}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			set(f)
			f.round()
			if f.version() != 3 || f.report().ClusterID != ownID {
				t.Fatalf("%+v, want version 3 under the ID %s", f.report(), ownID)
			}
		})
	}
}

func TestRunRaisesInTheBackgroundUntilItsContextEnds(t *testing.T) {
	f := newFixture()
	// The defaults: a real clock, a random ID, the process logger.
	r := NewRaiser(f.report, f, f, f, Options{Look: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	wait.Until(t, wait.DefaultTimeout, "the version to rise", func() bool { return f.version() == 3 })
	cancel()
	<-done
	if id := f.report().ClusterID; id == "" || id == generated {
		t.Fatalf("cluster ID = %q, want a random one", id)
	}
	if d := NewRaiser(f.report, f, f, f, Options{}).opts; d.Look != defaultLook || d.Retry != defaultRetry {
		t.Fatalf("default options = %+v", d)
	}
}
