package raft

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	guardTestKey  = "codeq/_guarded"
	guardTestTask = "codeq/tasks/a"
	refusedValue  = "refused"
)

var errRefusedValue = errors.New("this node cannot apply it")

// recordingGuard refuses one value and remembers what it was told.
type recordingGuard struct {
	mu      sync.Mutex
	applied []string
	refused []error
}

func (g *recordingGuard) guard() *KeyGuard {
	return &KeyGuard{
		Key: []byte(guardTestKey),
		Accept: func(value []byte) error {
			if string(value) == refusedValue {
				return errRefusedValue
			}
			return nil
		},
		Applied: func(value []byte) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.applied = append(g.applied, string(value))
		},
		Refused: func(reason error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.refused = append(g.refused, reason)
		},
	}
}

// refusals returns how often the guard was told that the node stopped.
func (g *recordingGuard) refusals() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.refused)
}

func (g *recordingGuard) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.applied)
}

// guardedEntry is the log entry SetGuarded replicates.
func guardedEntry(t *testing.T, db *pebbledb.DB, value string) *hraft.Log {
	t.Helper()
	repr := buildBatchRepr(t, db, func(b *pebbledb.Batch) { _ = b.Set([]byte(guardTestKey), []byte(value), nil) })
	return &hraft.Log{Type: hraft.LogCommand, Data: repr, Extensions: []byte(value)}
}

func plainEntry(t *testing.T, db *pebbledb.DB, key, value string) *hraft.Log {
	t.Helper()
	repr := buildBatchRepr(t, db, func(b *pebbledb.Batch) { _ = b.Set([]byte(key), []byte(value), nil) })
	return &hraft.Log{Type: hraft.LogCommand, Data: repr}
}

func stored(t *testing.T, db *pebbledb.DB, key string) string {
	t.Helper()
	value, closer, err := db.Get([]byte(key))
	if errors.Is(err, pebbledb.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer closer.Close()
	return string(value)
}

func requireRefused(t *testing.T, what string, response any) {
	t.Helper()
	err, _ := response.(error)
	var refused *RefusedError
	if !errors.As(err, &refused) || !errors.Is(err, errRefusedValue) || !strings.Contains(err.Error(), errRefusedValue.Error()) {
		t.Fatalf("%s: %v, want a RefusedError with the guard's reason", what, response)
	}
}

func TestGuardLetsAnAcceptedValueThrough(t *testing.T) {
	db, inner := openFSMTestDB(t)
	var g recordingGuard
	guarded := newGuardedFSM(inner, *g.guard())
	for _, entry := range []*hraft.Log{guardedEntry(t, db, "one"), plainEntry(t, db, guardTestTask, "task"), nil} {
		if response := guarded.Apply(entry); response != nil {
			t.Fatalf("Apply = %v", response)
		}
	}
	if stored(t, db, guardTestKey) != "one" || stored(t, db, guardTestTask) != "task" {
		t.Fatal("an accepted entry is not in the store")
	}
	if got := g.seen(); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("the guard was told of %q, want the guarded value only", got)
	}
}

// The entries after a refused value were written for nodes that can apply
// it, so none of them reaches the store, and no snapshot may claim them.
func TestGuardStopsAtARefusedValue(t *testing.T) {
	db, inner := openFSMTestDB(t)
	var g recordingGuard
	guarded := newGuardedFSM(inner, *g.guard())
	if response := guarded.Apply(guardedEntry(t, db, "one")); response != nil {
		t.Fatalf("Apply = %v", response)
	}
	requireRefused(t, "the refused value", guarded.Apply(guardedEntry(t, db, refusedValue)))
	requireRefused(t, "an entry after it", guarded.Apply(plainEntry(t, db, guardTestTask, "task")))
	requireRefused(t, "an acceptable value after it", guarded.Apply(guardedEntry(t, db, "two")))
	_, err := guarded.Snapshot()
	requireRefused(t, "a snapshot after it", err)
	requireRefused(t, "a restore after it", guarded.Restore(io.NopCloser(bytes.NewReader(nil))))
	if stored(t, db, guardTestKey) != "one" || stored(t, db, guardTestTask) != "" {
		t.Fatalf("the store moved on: guarded %q, task %q", stored(t, db, guardTestKey), stored(t, db, guardTestTask))
	}
	if got := g.seen(); !slices.Equal(got, []string{"one"}) || g.refusals() != 1 || !errors.Is(g.refused[0], errRefusedValue) {
		t.Fatalf("the guard was told of %q applied and of %v refused", got, g.refused)
	}
}

// An entry the store fails to apply is not reported as applied.
func TestGuardIsNotToldOfAnEntryThatFailed(t *testing.T) {
	_, inner := openFSMTestDB(t)
	var g recordingGuard
	guarded := newGuardedFSM(inner, *g.guard())
	if response := guarded.Apply(&hraft.Log{Type: hraft.LogCommand, Data: []byte{1, 2}, Extensions: []byte("one")}); response == nil {
		t.Fatal("a corrupt entry was applied")
	}
	if got := g.seen(); len(got) != 0 {
		t.Fatalf("the guard was told of %q", got)
	}
}

// snapshotOf returns the snapshot stream of a store with the given keys.
func snapshotOf(t *testing.T, pairs map[string]string) io.ReadCloser {
	t.Helper()
	db, inner := openFSMTestDB(t)
	for key, value := range pairs {
		if err := db.Set([]byte(key), []byte(value), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := inner.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Release()
	var stream bytes.Buffer
	if err := statecopy.Write(&stream, snapshot.(*fsmSnapshot).snap); err != nil {
		t.Fatal(err)
	}
	return io.NopCloser(&stream)
}

func TestGuardJudgesASnapshotBeforeItReplacesTheState(t *testing.T) {
	large := strings.Repeat("x", 100_000) // the stream is longer than what the guard reads ahead
	cases := map[string]struct {
		snapshot map[string]string
		refused  bool
		task     string // what the store holds afterwards
		told     []string
	}{
		"accepted":            {snapshot: map[string]string{guardTestKey: "two", guardTestTask: large}, task: large, told: []string{"two"}},
		"without a value":     {snapshot: map[string]string{guardTestTask: large}, task: large},
		"empty":               {snapshot: nil, task: ""},
		"refused":             {snapshot: map[string]string{guardTestKey: refusedValue, guardTestTask: large}, refused: true, task: "before"},
		"another key's value": {snapshot: map[string]string{guardTestTask: refusedValue}, task: refusedValue},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db, inner := openFSMTestDB(t)
			if err := db.Set([]byte(guardTestTask), []byte("before"), pebbledb.NoSync); err != nil {
				t.Fatal(err)
			}
			var g recordingGuard
			guarded := newGuardedFSM(inner, *g.guard())
			guarded.running.Store(true)
			err := guarded.Restore(snapshotOf(t, tc.snapshot))
			if tc.refused {
				requireRefused(t, "Restore", err)
				requireRefused(t, "an entry after it", guarded.Apply(plainEntry(t, db, guardTestTask, "task")))
			} else if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if stops := g.refusals(); (stops == 1) != tc.refused {
				t.Errorf("the guard was told %d times that the node stopped", stops)
			}
			if got := stored(t, db, guardTestTask); got != tc.task {
				t.Errorf("the store holds %.20q, want %.20q", got, tc.task)
			}
			if got := g.seen(); !slices.Equal(got, tc.told) {
				t.Errorf("the guard was told of %q, want %q", got, tc.told)
			}
		})
	}
}

// While Raft starts it tries the snapshots on this node's disk, newest first.
// One of them can come from a cluster this node was pointed at by mistake; the
// older one is still good.
func TestARefusedSnapshotOnDiskIsPassedOver(t *testing.T) {
	db, inner := openFSMTestDB(t)
	var g recordingGuard
	guarded := newGuardedFSM(inner, *g.guard())
	requireRefused(t, "the newest snapshot", guarded.Restore(snapshotOf(t, map[string]string{guardTestKey: refusedValue})))
	if err := guarded.explain(errors.New("failed to load any existing snapshots")); !errors.Is(err, errRefusedValue) ||
		!strings.Contains(err.Error(), "failed to load any existing snapshots") {
		t.Errorf("a start that fails now says %v, want both errors", err)
	}
	if err := guarded.Restore(snapshotOf(t, map[string]string{guardTestKey: "one", guardTestTask: "task"})); err != nil {
		t.Fatalf("the older snapshot: %v", err)
	}
	if got := stored(t, db, guardTestTask); got != "task" || g.refusals() != 0 {
		t.Fatalf("the store holds %q and the node stopped %d times", got, g.refusals())
	}
	other := errors.New("other")
	if err := (*guardedFSM)(nil).explain(other); !errors.Is(err, other) {
		t.Errorf("explain without a guard = %v", err)
	}
}

// What is wrong with a stream the guard cannot read is reported by the state
// machine, and the node is not stopped by it.
func TestGuardLeavesAMalformedSnapshotToTheStateMachine(t *testing.T) {
	_, inner := openFSMTestDB(t)
	guarded := newGuardedFSM(inner, *new(recordingGuard).guard())
	for _, stream := range []string{"", "nonsense", "CDQS"} {
		err := guarded.Restore(io.NopCloser(strings.NewReader(stream)))
		var refused *RefusedError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("Restore(%q) = %v, want the state machine's error", stream, err)
		}
	}
	if err := guarded.Restore(snapshotOf(t, map[string]string{guardTestKey: "one"})); err != nil {
		t.Fatalf("a good snapshot after a malformed one: %v", err)
	}
}

// A state machine without a guard applies a guarded entry like any other, and
// a DB without one writes none.
func TestWithoutAGuardAGuardedEntryIsAnOrdinaryWrite(t *testing.T) {
	db, inner := openFSMTestDB(t)
	if response := inner.Apply(guardedEntry(t, db, "one")); response != nil {
		t.Fatalf("Apply = %v", response)
	}
	if got := stored(t, db, guardTestKey); got != "one" {
		t.Fatalf("the store holds %q", got)
	}
	d := openSingleNodeDB(t)
	if err := d.SetGuarded([]byte("one"), d.LeadershipEpoch()); !errors.Is(err, errNoGuard) {
		t.Fatalf("SetGuarded without a guard = %v", err)
	}
}

func TestHasStateTellsARaftStoreFromAnother(t *testing.T) {
	db, _ := openFSMTestDB(t)
	if err := db.Set([]byte(guardTestTask), []byte("task"), pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	if found, err := HasState(db); found || err != nil {
		t.Fatalf("HasState of a store without Raft = %t, %v", found, err)
	}
	if found, err := HasState(openSingleNodeDB(t).Raw()); !found || err != nil {
		t.Fatalf("HasState of a voter = %t, %v", found, err)
	}

	// A node that no group has reached yet. Raft has written to its store all the same.
	waiting, err := Open(t.Context(), Config{
		Path: t.TempDir(), SelfID: "node-1", BindAddr: "127.0.0.1:0", HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = waiting.Close() })
	if _, closer, err := waiting.Raw().Get(slices.Concat(stableKeyPrefix, termKey)); err != nil {
		t.Fatalf("Raft has written no term: %v", err)
	} else if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if found, err := HasState(waiting.Raw()); found || err != nil {
		t.Fatalf("HasState of a node that was never in a group = %t, %v", found, err)
	}
}

// guardedPair is a group of two voters, each with its own guard.
func guardedPair(t *testing.T, guards map[string]*KeyGuard) map[string]*DB {
	t.Helper()
	peers := map[string]string{}
	for id := range guards {
		peers[id] = freeLoopbackAddr(t)
	}
	nodes := map[string]*DB{}
	for id, guard := range guards {
		d, err := Open(context.Background(), Config{
			Path: t.TempDir(), SelfID: id, BindAddr: peers[id], Bootstrap: true, PeerAddrs: peers,
			HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeout: 2 * time.Second,
			Guard: guard,
		})
		if err != nil {
			t.Fatalf("[%s] Open: %v", id, err)
		}
		t.Cleanup(func() { _ = d.Close() })
		nodes[id] = d
	}
	return nodes
}

// setGuardedOnLeader writes a value through whichever node leads.
func setGuardedOnLeader(t *testing.T, nodes map[string]*DB, value string) (leader, follower *DB) {
	t.Helper()
	wait.Until(t, 10*time.Second, "a leader to replicate "+value, func() bool {
		for id, d := range nodes {
			if !d.IsLeader() || d.SetGuarded([]byte(value), d.LeadershipEpoch()) != nil {
				continue
			}
			for other, f := range nodes {
				if other != id {
					leader, follower = d, f
				}
			}
			return true
		}
		return false
	})
	return leader, follower
}

func TestSetGuardedReachesTheGuardOfEveryMember(t *testing.T) {
	guards := map[string]*recordingGuard{"node-1": {}, "node-2": {}}
	nodes := guardedPair(t, map[string]*KeyGuard{"node-1": guards["node-1"].guard(), "node-2": guards["node-2"].guard()})
	leader, follower := setGuardedOnLeader(t, nodes, "one")
	for id, g := range guards {
		wait.Until(t, 10*time.Second, id+"'s guard to see the value", func() bool { return slices.Contains(g.seen(), "one") })
	}
	if err := follower.SetGuarded([]byte("two"), follower.LeadershipEpoch()); !errors.Is(err, ErrNotLeader) {
		t.Errorf("SetGuarded on the follower = %v, want ErrNotLeader", err)
	}
	// A value decided in an earlier leadership is stale, although this node
	// leads: another leader may have written the key since.
	if err := leader.SetGuarded([]byte("two"), leader.LeadershipEpoch()-1); !errors.Is(err, ErrNotLeader) {
		t.Errorf("SetGuarded decided in another leadership = %v, want ErrNotLeader", err)
	}
	members, err := leader.Members()
	slices.Sort(members)
	if err != nil || !slices.Equal(members, []string{"node-1", "node-2"}) {
		t.Errorf("Members() = %v, %v", members, err)
	}
}

// A member that refuses a value keeps the state it had, although the group
// commits the value and what comes after it.
func TestAMemberThatRefusesAValueAppliesNothingMore(t *testing.T) {
	open := KeyGuard{Key: []byte(guardTestKey), Accept: func([]byte) error { return nil }, Applied: func([]byte) {}}
	var strict recordingGuard
	nodes := guardedPair(t, map[string]*KeyGuard{"node-1": &open, "node-2": strict.guard()})
	setGuardedOnLeader(t, nodes, "one")
	wait.Until(t, 10*time.Second, "node-2 to apply the first value", func() bool { return slices.Contains(strict.seen(), "one") })

	// node-1 proposes the refused value; leadership may have to move there.
	wait.Until(t, 20*time.Second, "node-1 to lead and commit the refused value", func() bool {
		if nodes["node-2"].IsLeader() {
			_ = nodes["node-2"].raft.LeadershipTransfer().Error()
			return false
		}
		return nodes["node-1"].IsLeader() && nodes["node-1"].SetGuarded([]byte(refusedValue), nodes["node-1"].LeadershipEpoch()) == nil
	})
	wait.Until(t, 10*time.Second, "node-2 to refuse the value", func() bool { return strict.refusals() == 1 })
	if err := nodes["node-1"].Set([]byte(guardTestTask), []byte("task")); err != nil {
		t.Fatalf("a write after the refused value: %v", err)
	}
	applied := nodes["node-1"].raft.LastIndex()
	wait.Until(t, 10*time.Second, "node-2 to receive the write", func() bool { return nodes["node-2"].raft.AppliedIndex() >= applied })
	if got := stored(t, nodes["node-2"].Raw(), guardTestTask); got != "" {
		t.Errorf("node-2 applied an entry after the value it refused: %q", got)
	}
	if got := stored(t, nodes["node-2"].Raw(), guardTestKey); got != "one" {
		t.Errorf("node-2 holds guarded value %q, want the last one it accepted", got)
	}
}
