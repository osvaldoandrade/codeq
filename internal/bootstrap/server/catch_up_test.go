package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// fakeReplica is a shard that lacks so many entries, or cannot say it.
type fakeReplica struct {
	entries uint64
	err     error
}

func (r fakeReplica) Behind() (uint64, error) { return r.entries, r.err }

func TestWhatANodeLacks(t *testing.T) {
	t.Parallel()
	var (
		whole     = fakeReplica{}
		near      = fakeReplica{entries: membership.MaxLag}
		far       = fakeReplica{entries: membership.MaxLag + 1}
		silent    = fakeReplica{err: raftpkg.ErrLeaderSilent}
		loading   = fakeReplica{err: &raftpkg.UnfinishedError{}}
		replaying = fakeReplica{err: &raftpkg.UnfinishedError{Replaying: true}}
	)
	const unheard = "the leader has not said yet how far the log is"
	c := &catchUp{}
	// Each look is at a node that has seen the ones before it.
	for _, look := range []struct {
		shards []replica
		lacks  string
	}{
		{[]replica{silent, silent}, "shard 0: " + unheard + ", shard 1: " + unheard},
		{[]replica{far, silent}, "shard 0: 1001 entries behind, shard 1: " + unheard},
		{[]replica{whole, loading}, "shard 1: loading a snapshot"},
		{[]replica{replaying, whole}, "shard 0: applying its log again"},
		{[]replica{whole, far}, "shard 1: 1001 entries behind"},
		{[]replica{far, whole}, "shard 0: 1001 entries behind"}, // all of them, at one look
		{[]replica{near, whole}, ""},
		{[]replica{far, silent}, ""}, // it was there once
		{[]replica{far, loading}, "shard 1: loading a snapshot"},
		{[]replica{far, replaying}, "shard 1: applying its log again"},
		{[]replica{far, silent}, ""},
	} {
		c.replicas = look.shards
		switch err := c.check(t.Context()); {
		case look.lacks == "" && err != nil:
			t.Errorf("shards %v: %v, want ready", look.shards, err)
		case look.lacks != "" && (err == nil || err.Error() != look.lacks):
			t.Errorf("shards %v: %v, want %q", look.shards, err, look.lacks)
		}
	}
}

func TestTheLogSaysWhatANodeLacks(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	l := &catchUpLog{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	lacks := &behindError{lacks: []string{"shard 2: 1240 entries behind"}}
	for i, look := range []struct {
		standing membership.Standing
		lacks    error
		lines    int
	}{
		{membership.Voter, lacks, 0}, // it has just started
		{membership.Voter, lacks, 1},
		{membership.NonVoter, lacks, 2},
		{membership.NotAdded, lacks, 2}, // nobody sends it anything
		{membership.Voter, nil, 2},
		{membership.Voter, lacks, 2},
		{membership.Voter, lacks, 3},
	} {
		l.look(look.standing, look.lacks)
		if got := strings.Count(logs.String(), "\n"); got != look.lines {
			t.Fatalf("after look %d there are %d lines, want %d:\n%s", i+1, got, look.lines, &logs)
		}
	}
	if got := strings.Count(logs.String(), `"event":"codeq_catching_up","lacks":"shard 2: 1240 entries behind"`); got != 3 {
		t.Errorf("%d lines name the shard and the distance, want 3:\n%s", got, &logs)
	}
}

// group is the only Raft group of a node.
func (n *raftTestNode) group() *raftpkg.DB {
	group, _ := n.app.RaftGroups[0].(*raftpkg.DB)
	return group
}

// awaitReport polls /readyz until a node gives an answer. The leader asks for a node
// that was away less and less often, so it can take a while. The node knows its leader
// all that time. If it is not to be ready, it must not say so at any time.
func (n *raftTestNode) awaitReport(t *testing.T, status int, body func() string) {
	t.Helper()
	var gotStatus int
	var want, got string
	if !wait.Poll(30*time.Second, func() bool {
		want = body()
		gotStatus, got = healthGet(t, n.server.URL, "/readyz")
		if gotStatus == http.StatusOK && status != http.StatusOK {
			t.Fatalf("%s is ready, and nothing has said yet that it lacks nothing", n.id)
		}
		return gotStatus == status && got == want
	}) {
		t.Fatalf("GET /readyz on %s = %d %s, want %d %s", n.id, gotStatus, got, status, want)
	}
}

func ready() string { return bodyReadyRaft }

// lengthen writes entries to the log of the cluster.
func (n *raftTestNode) lengthen(t *testing.T, entries int) {
	t.Helper()
	for range entries {
		if err := n.group().Set([]byte("codeq/test/log"), []byte("longer")); err != nil {
			t.Fatal(err)
		}
	}
}

// A node that was away says how much it lacks, and is ready when it has caught up.
func TestANodeIsReadyOnceItHasCaughtUp(t *testing.T) {
	s := startNewLeaderSuite(t)
	leader, others := s.leader(t)
	away := others[0]
	away.awaitReport(t, http.StatusOK, ready)
	if err := away.shutdown(); err != nil {
		t.Fatal(err)
	}
	leader.lengthen(t, membership.MaxLag+200)

	s.apply[away.id].Close()
	back := s.start(t, away.id)
	s.nodes = append(s.nodes, back)
	back.awaitReport(t, http.StatusServiceUnavailable, func() string {
		behind := leader.group().Progress().LastIndex - back.group().Progress().AppliedIndex
		if behind <= membership.MaxLag {
			t.Fatalf("it is only %d entries behind; the test proves nothing", behind)
		}
		return bodyLacks(fmt.Sprintf("shard 0: %d entries behind", behind))
	})

	s.apply[away.id].Open()
	back.awaitReport(t, http.StatusOK, ready)
}

// A cluster whose nodes all start at once does not wait for itself, however much
// they have to apply.
func TestAClusterThatStartsAtOnceBecomesReady(t *testing.T) {
	s := startNewLeaderSuite(t)
	leader, _ := s.leader(t)
	leader.lengthen(t, membership.MaxLag+200)
	stopped := s.nodes
	for _, n := range stopped {
		if err := n.shutdown(); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range stopped {
		s.nodes = append(s.nodes, s.start(t, n.id))
	}
	for _, n := range s.nodes[len(stopped):] {
		n.awaitReport(t, http.StatusOK, ready)
	}
}

// A node that gets no log for a while, and whose leader has cut its own meanwhile,
// gets a snapshot. It serves while the snapshot replaces its store. Nobody may take
// what is there for the state: a task that exists would be gone.
func TestNobodyReadsAStoreThatASnapshotFills(t *testing.T) {
	var load hold.Gate
	raftBeforeLoad = func(string) { load.Wait() }
	t.Cleanup(func() { raftBeforeLoad = nil })
	s := startNewLeaderSuite(t, func(raft *config.RaftConfig) { raft.TrailingLogs = 1 })
	t.Cleanup(load.Open)
	leader, others := s.leader(t)
	node := others[0]
	s.must(t, leader, http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"SYNC","payload":{},"taskId":"kept"}`)
	reads := []string{"/tasks/kept", "/admin/queues/SYNC", "/admin/queues/SYNC/tasks?state=ready"}
	wait.Until(t, wait.DefaultTimeout, node.id+" to have the task", func() bool { return s.call(node, http.MethodGet, reads[0], "").status == http.StatusOK })
	for _, path := range reads[1:] {
		if got := s.must(t, node, http.StatusOK, http.MethodGet, path, ""); !strings.Contains(got.body, `"ready":1`) && !strings.Contains(got.body, "kept") {
			t.Fatalf("GET %s = %s; the task is not in it", path, got.body)
		}
	}
	node.awaitReport(t, http.StatusOK, ready)

	// With its state machine at a stop the node takes no more of the log at some
	// point, and the leader cuts what the node lacks. The entries that are on their
	// way still arrive, so it has to lack more than those. A node that is only slow
	// for a moment lacks nothing in the end, and gets no snapshot.
	onTheirWay := hraft.DefaultMaxRPCsInFlight * hraft.DefaultConfig().MaxAppendEntries
	s.apply[node.id].Close()
	for cut := uint64(0); cut <= node.group().Progress().LastIndex+uint64(onTheirWay); {
		if cut > 20_000 {
			t.Fatal("the node takes the whole log although it applies nothing")
		}
		leader.lengthen(t, onTheirWay)
		cut = leader.group().Progress().LastIndex - 1 // TrailingLogs keeps the last one
		if err := leader.group().Snapshot(); err != nil {
			t.Fatal(err)
		}
	}
	load.Close()
	s.apply[node.id].Open()
	wait.Until(t, 30*time.Second, "a snapshot on its way into the store", func() bool { return load.Waiting() == 1 })

	s.unavailable(t, node, reads)
	if status, body := healthGet(t, node.server.URL, "/readyz"); status != http.StatusServiceUnavailable || body != bodyLacks("shard 0: loading a snapshot") {
		t.Errorf("GET /readyz = %d %s", status, body)
	}

	load.Open()
	node.awaitReport(t, http.StatusOK, ready)
	for _, path := range reads {
		s.must(t, node, http.StatusOK, http.MethodGet, path, "")
	}
}

// unavailable fails unless a node answers every read with 503 leader_unavailable.
func (s *newLeaderSuite) unavailable(t *testing.T, node *raftTestNode, reads []string) {
	t.Helper()
	for _, path := range reads {
		if got := s.call(node, http.MethodGet, path, ""); got.err != nil || got.status != http.StatusServiceUnavailable || !strings.Contains(got.body, `"error":"leader_unavailable"`) {
			t.Errorf("GET %s = %d %s (%v), want 503 leader_unavailable", path, got.status, got.body, got.err)
		}
	}
}

// A node that applies its log again begins with the state of its newest snapshot, or with
// a mix of two. It has answered from a newer one before. It serves meanwhile, and nobody
// may read there that a task is gone that this node has shown.
func TestNobodyReadsAStateThatTheNodeHadLeftBehind(t *testing.T) {
	s := startNewLeaderSuite(t)
	leader, others := s.leader(t)
	node := others[0]
	dir := filepath.Join(s.dir, node.id)
	reads := []string{"/tasks/early", "/tasks/late", "/admin/queues/SYNC", "/admin/queues/SYNC/tasks?state=ready"}
	create := func(id string) {
		t.Helper()
		s.must(t, leader, http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":"SYNC","payload":{},"taskId":%q}`, id))
		wait.Until(t, wait.DefaultTimeout, node.id+" to have the task", func() bool { return s.call(node, http.MethodGet, "/tasks/"+id, "").status == http.StatusOK })
	}
	create("early")
	if err := node.group().Snapshot(); err != nil {
		t.Fatal(err)
	}
	create("late")

	again := func(between func()) *raftTestNode {
		t.Helper()
		if err := node.shutdown(); err != nil {
			t.Fatal(err)
		}
		between()
		back := s.start(t, node.id)
		s.nodes = append(s.nodes, back)
		return back
	}
	s.apply[node.id].Close()
	node = again(func() { editRaw(t, dir, func(*pebbledb.DB) error { return nil }) }) // as a start without Raft would
	if at := node.group().StartPoint(); at.Replay == "" || at.Snapshot == 0 {
		t.Fatalf("started at %+v, want a snapshot and the log after it", at)
	}
	s.unavailable(t, node, reads)
	wait.Until(t, wait.DefaultTimeout, "the leader to say how much of the log is committed", func() bool { return s.apply[node.id].Waiting() == 1 })
	s.unavailable(t, node, reads)
	if status, body := healthGet(t, node.server.URL, "/readyz"); status != http.StatusServiceUnavailable || body != bodyLacks("shard 0: applying its log again") {
		t.Errorf("GET /readyz = %d %s", status, body)
	}
	s.apply[node.id].Open()
	node.awaitReport(t, http.StatusOK, ready)
	for _, path := range reads {
		s.must(t, node, http.StatusOK, http.MethodGet, path, "")
	}

	// Starts that end before the group opens leave everything as it was.
	node = again(func() {
		for range 2 {
			stores, err := openPebbleShards(pebbleConfig{Path: dir, NumShards: 1}, testSizing(), openedDirectory(t, dir, 1), true)
			if err != nil {
				t.Fatal(err)
			}
			closePebbleDBs(stores)
		}
	})
	if at := node.group().StartPoint(); at.Replay != "" || at.Resumed == 0 {
		t.Errorf("started at %+v, want that it goes on from its store", at)
	}
	for _, path := range reads {
		s.must(t, node, http.StatusOK, http.MethodGet, path, "")
	}
}
