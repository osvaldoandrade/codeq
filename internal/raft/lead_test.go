package raft

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestWhatTheLeadersSayAboutTheLog(t *testing.T) {
	entries := func(term, commit uint64) any {
		return &hraft.AppendEntriesRequest{Term: term, LeaderCommitIndex: commit}
	}
	var l lead
	for _, after := range []struct {
		what         string
		request      any
		commit, term uint64
	}{
		{"a heartbeat", entries(3, 0), 0, 0},
		{"entries", entries(3, 10), 10, 3},
		{"entries that others have overtaken", entries(3, 8), 10, 3},
		{"more entries", entries(3, 12), 12, 3},
		{"a heartbeat of the next leader", entries(4, 0), 12, 3},
		{"the next leader, which knows less yet", entries(4, 11), 12, 4},
		{"the leader before it", entries(3, 12), 12, 4},
		{"a snapshot", &hraft.InstallSnapshotRequest{Term: 5, LastLogIndex: 99}, 12, 4},
		{"an election", &hraft.RequestVoteRequest{Term: 6, LastLogIndex: 99}, 12, 4},
	} {
		l.hear(after.request)
		if commit, term := l.committed(); commit != after.commit || term != after.term {
			t.Fatalf("after %s: entry %d in term %d, want %d in %d", after.what, commit, term, after.commit, after.term)
		}
	}
}

// awaitBehind waits until the voter says that it lacks so many entries, or gives
// the error.
func (v *raftVoter) awaitBehind(t *testing.T, when string, entries uint64, reason error) {
	t.Helper()
	var (
		got uint64
		err error
	)
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		got, err = v.Behind()
		return got == entries && errors.Is(err, reason)
	}) {
		t.Fatalf("%s: %d entries behind, %v, want %d, %v", when, got, err, entries, reason)
	}
}

// The commit index of hashicorp/raft stops at the last entry that a follower has
// received, so a short log looks complete. The leader says how long it is.
func TestAFollowerKnowsHowMuchOfTheLogItLacks(t *testing.T) {
	voter := &raftVoter{network: &memoryNetwork{}, cfg: Config{SelfID: "n1", BindAddr: "voter-n1", HeartbeatMS: 60_000, ElectionMS: 60_000, LeaderLeaseMS: 60_000}}
	follower := newcomer(t, []*raftVoter{voter}, "n1")
	leader := newPeer(t, follower)
	log := history{}.extend(5, 30)
	said := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	follower.awaitBehind(t, "before anybody has spoken to it", 0, ErrLeaderSilent)

	said(leader.lead(5, 0))
	follower.awaitBehind(t, "after a heartbeat", 0, ErrLeaderSilent)

	said(leader.lead(5, 2000, log[:10]...))
	follower.awaitBehind(t, "after 10 of 2000 entries", 1990, nil)
	if own, shown := follower.raft.CommitIndex(), follower.GroupState(); own != 10 || shown.CommitIndex != 2000 || shown.AppliedIndex != 10 {
		t.Errorf("Raft has a commit index of %d, and the metrics show %d of %d entries, want 10, and 10 of 2000", own, shown.AppliedIndex, shown.CommitIndex)
	}

	said(leader.lead(6, 0))
	follower.awaitBehind(t, "after a heartbeat of the next leader", 0, ErrLeaderSilent)
	if shown := follower.GroupState(); shown.CommitIndex != 2000 {
		t.Errorf("the metrics show %d entries, and 2000 are committed", shown.CommitIndex)
	}

	said(leader.lead(6, 30, log[10:]...))
	follower.awaitBehind(t, "after the entries of the next leader, which knows less", 1970, nil)
}

// Raft waits before it sends entries again to a node that did not answer, longer after
// each attempt and ten seconds in the end. Its heartbeats go on meanwhile, so a node
// that is back knows its leader long before it can know what it has missed.
func TestANodeThatIsBackLearnsNothingFromHeartbeats(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 5)
	leader := leaderOf(t, voters)
	back := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	back.awaitState(t, written(5))
	back.stop(t)
	write(t, voters, 6, 20)

	back.network.starve(back.cfg.BindAddr)
	back.start(t)
	var last time.Time
	for heard := 1; heard <= 3; heard++ {
		wait.Until(t, wait.DefaultTimeout, "a heartbeat", func() bool { return back.raft.LastContact().After(last) })
		last = back.raft.LastContact()
		if entries, err := back.Behind(); !errors.Is(err, ErrLeaderSilent) {
			t.Fatalf("after %d heartbeats: %d entries behind, %v, want %v", heard, entries, err, ErrLeaderSilent)
		}
	}
	if id, _ := back.LeaderInfo(); id == "" {
		t.Fatal("the node does not know its leader; the test is about one that does")
	}

	back.stop(t) // the leader would wait ten seconds for the answer to what was lost
	back.network.starve("")
	back.start(t)
	back.awaitBehind(t, "with the entries", 0, nil)
	back.awaitState(t, written(20))
}

// A leader learns with its first entry how much of its log is committed. Before that
// all of it counts, so a node that has a log to apply after a start says so.
func TestALeaderKnowsHowMuchOfItsLogItHasNotApplied(t *testing.T) {
	voters := startVoters(t, 2, false)
	leader, other := voters[0], voters[1]
	write(t, voters, 1, 5)
	leader.stop(t)
	other.stop(t)
	leader.network.starve(other.cfg.BindAddr)
	other.cfg.HeartbeatMS, other.cfg.ElectionMS = 60_000, 60_000 // it votes, and does not stand
	leader.start(t)
	other.start(t)
	wait.Until(t, wait.DefaultTimeout, "the voter to lead", leader.leads)
	leader.awaitBehind(t, "before its first entry is committed", leader.raft.LastIndex(), nil)
}

// A disk that is slow leaves a leader behind its own log.
func TestALeaderCountsWhatWaitsForItsDisk(t *testing.T) {
	var apply hold.Gate
	voters := startVoters(t, 1, false)
	v := leaderOf(t, voters)
	write(t, voters, 1, 3)
	v.awaitBehind(t, "with every write applied", 0, nil)

	v.fsm.beforeApply = func(uint64) { apply.Wait() }
	apply.Close()
	t.Cleanup(apply.Open)
	b := v.Batch()
	defer b.Close()
	if err := numbered(b, 4); err != nil {
		t.Fatal(err)
	}
	repr := b.Repr()
	var waiting []hraft.ApplyFuture
	for range 7 {
		waiting = append(waiting, v.raft.Apply(repr, time.Second))
	}
	v.awaitBehind(t, "with seven writes that wait for the disk", 7, nil)
	apply.Open()
	for _, f := range waiting {
		if err := f.Error(); err != nil {
			t.Fatal(err)
		}
	}
	v.awaitBehind(t, "when the disk has them", 0, nil)
}

// expectWhole fails unless the store can be read, and returns the number of the
// state in it.
func (d *DB) expectWhole(t *testing.T, when string) uint64 {
	t.Helper()
	view, err := d.View()
	if err != nil {
		t.Errorf("%s: %v", when, err)
	}
	return view
}

func (d *DB) expectLoading(t *testing.T, when string) {
	t.Helper()
	_, err := d.View()
	_, behind := d.Behind()
	for _, err := range []error{err, behind} {
		unfinished := (*UnfinishedError)(nil)
		if !errors.As(err, &unfinished) || unfinished.Replaying || !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("%s: %v, want that a snapshot is being loaded", when, err)
		}
	}
}

// From the moment a snapshot empties the store until all of it is there, the store
// must not be read, and nobody is told that something in it has changed.
func TestAStateIsUnfinishedWhileASnapshotIsLoaded(t *testing.T) {
	n, h := ranNode(t, false, true)
	defer n.close(t)
	d := &DB{fsm: n.fsm}
	before := d.expectWhole(t, "after 20 entries")
	loads, told := 0, 0
	n.fsm.beforeLoad = func() {
		loads++
		d.expectLoading(t, "with an empty store")
	}
	n.fsm.applied = func([]byte) {
		told++
		d.expectWhole(t, "when somebody is told of a change")
	}

	if err := n.keepSnapshot(26, 2, h[:26].snapshotAt(t)); err != nil {
		t.Fatal(err)
	}
	whole := n.snaps.done[1]
	half := &memSnapshot{meta: whole.meta, store: n.snaps}
	half.content.Write(whole.content.Bytes()[:whole.content.Len()-20])
	n.snaps.done = []*memSnapshot{half}
	_, rc, err := n.snaps.Open(half.meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.fsm.Restore(rc); err == nil {
		t.Fatal("half a snapshot was restored")
	}
	// The next leader still has the entries that this one had cut from its log.
	n.append(t, h[20:24]...)
	n.commit(t, 24)
	d.expectLoading(t, "with entries on top of half a snapshot")
	if _, err := n.fsm.Snapshot(); !errors.Is(err, errUnfinished) {
		t.Errorf("a snapshot of half a state: %v", err)
	}
	if loads != 1 || told != 0 {
		t.Errorf("%d loads, and %d changes of half a state were told, want 1 and 0", loads, told)
	}

	n.snaps.done = []*memSnapshot{whole}
	n.install(t)
	if after := d.expectWhole(t, "with the snapshot"); after == before || loads != 2 || told != 1 {
		t.Errorf("view %d, before it %d; %d loads, and %d changes were told, want 2 and 1", after, before, loads, told)
	}
}

// A snapshot of the leader can break off while the node applies its log again. What is
// left is half a state, and the entry that the node waited for does not make it whole.
func TestHalfASnapshotEndsNoReplay(t *testing.T) {
	n, h := ranNode(t, false, true)
	defer func() { n.close(t) }()
	n.append(t, h[20:24]...)
	n.openAnew(t)
	n.begin(t)
	n.commit(t, 14)
	n.expectReplaying(t, "before the snapshot")
	d := &DB{fsm: n.fsm}

	if err := n.keepSnapshot(26, 2, h[:26].snapshotAt(t)); err != nil {
		t.Fatal(err)
	}
	whole := n.snaps.done[1]
	half := &memSnapshot{meta: whole.meta, store: n.snaps}
	half.content.Write(whole.content.Bytes()[:whole.content.Len()-20])
	n.snaps.done = []*memSnapshot{half}
	_, rc, err := n.snaps.Open(half.meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.fsm.Restore(rc); err == nil {
		t.Fatal("half a snapshot was restored")
	}
	d.expectLoading(t, "with half a snapshot")
	n.commit(t, 24) // the last write that the node had
	d.expectLoading(t, "with the rest of the log on top of half a snapshot")
	if _, err := n.fsm.Snapshot(); !errors.Is(err, errUnfinished) {
		t.Errorf("a snapshot of half a state: %v", err)
	}

	n.snaps.done = []*memSnapshot{whole}
	n.install(t)
	d.expectWhole(t, "with the snapshot")
	requireState(t, n.store.DB(), h.after(t, 26), "with the snapshot")
}

// The state is unfinished as well while a node builds it again, because the log has
// lost an entry that the store holds. It had the entries before that one, and Raft
// hands over some of them after the snapshot is loaded.
func TestAStateIsUnfinishedWhileItIsBuiltAgain(t *testing.T) {
	for _, reached := range []uint64{10, 13, 15} {
		t.Run(fmt.Sprintf("%d handed over", reached), func(t *testing.T) {
			n, h := ranNode(t, false, true)
			defer n.close(t)
			n.reopen(t)
			n.begin(t)
			n.commit(t, reached)
			d := &DB{fsm: n.fsm}
			before, loads, told := d.expectWhole(t, "after the start"), 0, 0
			n.fsm.beforeLoad = func() {
				loads++
				d.expectLoading(t, "with an empty store")
			}
			n.fsm.applied = func([]byte) { told++ }
			agreed := h[:15].extend(3, 1)
			n.append(t, agreed...) // the entries from 16 on are others now
			for i := reached + 1; i <= 15; i++ {
				n.expectReplaying(t, fmt.Sprintf("before entry %d", i))
				n.commit(t, i)
			}
			if after := d.expectWhole(t, "when it is built again"); after == before || loads != 1 || told != 1 {
				t.Errorf("view %d, before it %d; %d loads, and %d changes were told, want 1 and 1", after, before, loads, told)
			}
			requireState(t, n.store.DB(), agreed.after(t, 15), "when it is built again")
		})
	}
}

// The log of a cluster that comes from a backup begins far above zero, and a shard
// may never see a write. Its store lacks nothing.
func TestAShardWithoutWritesHoldsTheWholeLog(t *testing.T) {
	const first = 1 << 50
	n := newDiskNode(t, false)
	defer n.close(t)
	entries := []*hraft.Log{{Index: first, Type: hraft.LogConfiguration}, {Index: first + 1, Type: hraft.LogNoop}, {Index: first + 2, Data: entryBatch(1, 1, 0)}}
	if err := n.logs.StoreLogs(entries); err != nil {
		t.Fatal(err)
	}
	if got := n.fsm.holdsUpTo(first + 1); got != first+1 {
		t.Errorf("without a write it holds %d, want %d", got, first+1)
	}
	if got := n.fsm.holdsUpTo(first + 2); got != first+1 {
		t.Errorf("with a write that it has not applied it holds %d, want %d", got, first+1)
	}
	n.fsm.ApplyBatch(entries[2:])
	if got := n.fsm.holdsUpTo(first + 2); got != first+2 {
		t.Errorf("with the write it holds %d, want %d", got, first+2)
	}
}
