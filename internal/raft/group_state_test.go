package raft

import (
	"context"
	"slices"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// caughtUp reports whether the voter has applied everything it knows to be
// committed.
func (v *raftVoter) caughtUp() bool {
	s := v.GroupState()
	return s.AppliedIndex == s.CommitIndex
}

// Raft reports entries as applied once it has handed them to the state machine.
// A node with a slow disk must not look healthy while they wait there.
func TestGroupStateShowsWhatTheStoreLacks(t *testing.T) {
	var apply hold.Gate
	voters := startVoters(t, 1, false)
	v := leaderOf(t, voters)
	write(t, voters, 1, 3)
	// A write is answered when the state machine has it, and Raft counts it as applied
	// a moment later.
	wait.Until(t, wait.DefaultTimeout, "Raft to count the three writes as applied", v.caughtUp)
	v.fsm.beforeApply = func(uint64) { apply.Wait() }
	before := v.GroupState()
	if before.AppliedIndex != before.CommitIndex {
		t.Fatalf("the state after three writes: %+v", before)
	}

	apply.Close()
	t.Cleanup(apply.Open)
	var waiting []hraft.ApplyFuture
	for i := 4; i <= 13; i++ {
		b := v.Batch()
		if err := numbered(b, i); err != nil {
			t.Fatal(err)
		}
		waiting = append(waiting, v.raft.Apply(slices.Clone(b.Repr()), time.Second))
		_ = b.Close()
	}
	wait.Until(t, wait.DefaultTimeout, "Raft to hand over the writes", func() bool { return v.raft.AppliedIndex() == before.CommitIndex+10 })
	if held := v.GroupState(); held.AppliedIndex != before.AppliedIndex || held.CommitIndex != before.CommitIndex+10 {
		t.Fatalf("with ten writes waiting for the disk: %+v, before them: %+v", held, before)
	}

	apply.Open()
	for _, f := range waiting {
		if err := f.Error(); err != nil {
			t.Fatal(err)
		}
	}
	if after := v.GroupState(); after.AppliedIndex != before.CommitIndex+10 || after.CommitIndex != after.AppliedIndex {
		t.Fatalf("with every write applied: %+v, before them: %+v", after, before)
	}
}

// An election leaves entries in the log that write nothing, and the state
// machine never sees them. They are no backlog, on any member and after a
// restart.
func TestGroupStateCountsOnlyWritesAsBacklog(t *testing.T) {
	voters := startVoters(t, 3, false)
	if err := leaderOf(t, voters).Barrier(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, v := range voters {
		wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to hear of the election", func() bool {
			return v.GroupState().CommitIndex > 0 && v.caughtUp()
		})
	}
	voters[1].stop(t)
	voters[1].start(t)
	wait.Until(t, wait.DefaultTimeout, "the restarted voter to catch up", func() bool {
		return voters[1].GroupState().CommitIndex > 0 && voters[1].caughtUp()
	})
}

func TestGroupStateFollowsAnElection(t *testing.T) {
	voters := startVoters(t, 3, false)
	old := leaderOf(t, voters)
	write(t, voters, 1, 1)
	term := old.GroupState().Term
	if s := old.GroupState(); !s.Leader || s.LastContact != 0 || s.Voters != 3 {
		t.Fatalf("the leader reports %+v", s)
	}
	old.stop(t)

	survivors := slices.DeleteFunc(slices.Clone(voters), func(v *raftVoter) bool { return v == old })
	leader := leaderOf(t, survivors)
	if s := leader.GroupState(); !s.Leader || s.Term <= term || s.LastContact != 0 {
		t.Fatalf("the new leader reports %+v, the one before led in term %d", s, term)
	}
	for _, v := range survivors {
		if v == leader {
			continue
		}
		wait.Until(t, wait.DefaultTimeout, "the follower to hear from the new leader", func() bool {
			s := v.GroupState()
			return !s.Leader && s.Term >= leader.GroupState().Term && s.LastContact > 0
		})
	}
}

// A voter that nobody has spoken to since it started is the one an operator
// looks for, so its silence counts from the start.
func TestGroupStateOfAVoterThatHeardFromNobody(t *testing.T) {
	voters := startVoters(t, 3, false)
	alone := voters[2]
	alone.stop(t)
	for _, v := range voters[:2] {
		v.stop(t)
	}
	alone.start(t)
	first := alone.GroupState()
	wait.Until(t, wait.DefaultTimeout, "the silence to grow", func() bool { return alone.GroupState().LastContact > first.LastContact })
	if first.Leader || first.LastContact > time.Since(alone.opened) {
		t.Fatalf("a voter alone reports %+v, %s after its start", first, time.Since(alone.opened))
	}
}

func TestGroupStateKnowsTheNewestSnapshot(t *testing.T) {
	voters := startVoters(t, 1, false)
	v := voters[0]
	write(t, voters, 1, 5)
	if at := v.GroupState().SnapshotAt; !at.IsZero() {
		t.Fatalf("a voter without a snapshot reports one from %s", at)
	}
	begun := time.Now().Truncate(time.Millisecond)
	if err := v.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	taken := v.GroupState().SnapshotAt
	if taken.Before(begun) || taken.After(time.Now()) {
		t.Fatalf("the snapshot was taken at %s, not between %s and now", taken, begun)
	}
	v.stop(t)
	v.start(t)
	if at := v.GroupState().SnapshotAt; !at.Equal(taken) {
		t.Fatalf("after a restart the snapshot is from %s, it was from %s", at, taken)
	}
}

// A voter can write its own snapshot while the leader sends it a newer one. The
// one that finishes last is not the newest one then.
func TestOlderSnapshotThatFinishesLastIsNotTheNewest(t *testing.T) {
	store, _ := newTestSweepingStore(t)
	create := func(index uint64) hraft.SnapshotSink {
		sink, err := store.Create(hraft.SnapshotVersionMax, index, 2, hraft.Configuration{}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		return sink
	}
	own, sent, dropped := create(10), create(50), create(90)
	for _, sink := range []hraft.SnapshotSink{sent, own} {
		if err := sink.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := dropped.Cancel(); err != nil {
		t.Fatal(err)
	}
	if latest := store.latest.Load(); latest.index != 50 {
		t.Fatalf("the newest snapshot is of entry %d, want 50", latest.index)
	}
}

// A scrape may come while the server stops. The voter has entries to look at
// in its log, and its store is closed.
func TestGroupStateAfterClose(t *testing.T) {
	voters := startVoters(t, 1, false)
	v := leaderOf(t, voters)
	if err := v.Barrier(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v.fsm.reached.Load() != 0 {
		t.Fatal("the state machine has seen a write; the test needs a log without one")
	}
	closed := v.DB
	v.stop(t)
	if s := closed.GroupState(); s.Leader || s.AppliedIndex != 0 {
		t.Fatalf("a closed voter reports %+v", s)
	}
}
