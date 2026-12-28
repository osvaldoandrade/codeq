package raft

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// offline opens the store of a voter that is stopped and closes it again
// without having opened the group: a process that dies during its start.
func (v *raftVoter) offline(t *testing.T, fn func(cfg Config, w *walsync.Writer) error) error {
	t.Helper()
	files, err := storeopen.Open(v.statePath(), &pebbledb.Options{Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := v.cfg
	cfg.StoreMarks, cfg.StreamLayer, cfg.BeforeApply = files.Marks(), nil, nil
	err = fn(cfg, walsync.NewWriter(files.DB(), cfg.FsyncOnCommit))
	if closed := files.Close(); closed != nil {
		t.Fatal(closed)
	}
	return err
}

// afterTheLoss is the first term of a group in these tests once it has gone on
// without lost members.
const afterTheLoss = 1 << 32

// goOnWith makes the voter go on with these voters when it starts the next time.
func (v *raftVoter) goOnWith(voters ...*raftVoter) func(cfg Config, w *walsync.Writer) error {
	v.cfg.Since = afterTheLoss
	var servers []membership.Server
	for _, stays := range voters {
		servers = append(servers, membership.Server{ID: stays.cfg.SelfID, RaftAddr: stays.cfg.BindAddr, Voter: true})
	}
	return func(cfg Config, w *walsync.Writer) error { return Recover(cfg, w, servers) }
}

// loseTheOthers stops every voter but one, and returns what that one knows
// once it has noticed.
func loseTheOthers(t *testing.T, voters []*raftVoter, left *raftVoter) membership.Stalled {
	t.Helper()
	for _, v := range voters {
		if v != left {
			v.stop(t)
		}
	}
	var alone membership.Stalled
	wait.Until(t, wait.DefaultTimeout, "a voter that hears no leader", func() bool {
		var err error
		if alone, err = left.Stalled(); err != nil {
			t.Fatal(err)
		}
		return alone.Silent > 100*time.Millisecond
	})
	return alone
}

func follower(t *testing.T, voters []*raftVoter) *raftVoter {
	t.Helper()
	leader := leaderOf(t, voters)
	return voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
}

// Two of three voters are lost for good. The third goes on alone from what its
// store holds, without loading or applying anything again, and stays the only
// voter after the next start.
func TestAVoterGoesOnWithoutTheLost(t *testing.T) {
	for _, withSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			voters := startVoters(t, 3, false)
			write(t, voters, 1, 60)
			left := follower(t, voters)
			left.awaitState(t, written(60))
			if s, err := left.Stalled(); err != nil || s.Silent != 0 {
				t.Fatalf("a follower that has a leader has heard of none for %s (%v)", s.Silent, err)
			}
			if withSnapshot {
				if err := left.Snapshot(); err != nil {
					t.Fatal(err)
				}
			}
			write(t, voters, 61, 80)
			left.awaitState(t, written(80))

			alone := loseTheOthers(t, voters, left)
			if len(alone.Servers) != 3 || alone.Last.Index != left.Progress().LastIndex || alone.Last.Term == 0 {
				t.Fatalf("the voter that is left knows %+v", alone)
			}
			left.stop(t)
			recover := left.goOnWith(left)
			left.idle = func(cfg Config, w *walsync.Writer) error {
				stored, err := Stored(cfg, w)
				if err != nil || stored.Last != alone.Last || !slices.Equal(stored.Servers, alone.Servers) {
					t.Errorf("the group is stored as %+v (%v) and was %+v before", stored, err, alone)
				}
				return recover(cfg, w)
			}
			left.start(t)
			requireState(t, left.pebble, written(80), "after the recovery")
			if at := left.StartPoint(); at.Resumed != alone.Last.Index || at.Replay != "" {
				t.Errorf("the group opened at %+v, want its state as it is", at)
			}
			if again, _ := left.sinceStart(); len(again) != 0 {
				t.Errorf("entries %v were applied again", again)
			}
			only := map[string]bool{left.cfg.SelfID: true}
			left.awaitVotes(t, only)
			write(t, voters, 81, 90)
			if term := left.Progress().Term; term <= afterTheLoss {
				t.Errorf("the group goes on in term %d", term)
			}
			if s, err := left.Stalled(); err != nil || s.Silent != 0 {
				t.Errorf("a leader has heard of none for %s (%v)", s.Silent, err)
			}

			left.stop(t)
			left.start(t)
			requireState(t, left.pebble, written(90), "after the next start")
			left.awaitVotes(t, only)
			write(t, voters, 91, 95)
		})
	}
}

// A write that a leader could not get confirmed is in its log, and nobody is
// left to say that it does not count.
func TestARecoveryKeepsWhatIsInTheLog(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 20)
	leader := leaderOf(t, voters)
	leader.awaitState(t, written(20))
	before := leader.Progress().LastIndex
	for _, v := range voters {
		if v != leader {
			v.stop(t)
		}
	}
	b := leader.Batch()
	defer b.Close()
	if err := numbered(b, 21); err != nil {
		t.Fatal(err)
	}
	if err := leader.Replicate(b.Repr()); err == nil {
		t.Fatal("a leader without a quorum has confirmed a write")
	}
	if last := leader.Progress().LastIndex; last <= before {
		t.Fatalf("the log ends at entry %d, as before the write; the test is about one that has it", last)
	}
	requireState(t, leader.pebble, written(20), "before the recovery")

	leader.stop(t)
	leader.idle = leader.goOnWith(leader)
	leader.start(t)
	requireState(t, leader.pebble, written(21), "after the recovery")
	write(t, voters, 22, 30)
}

// The process can die anywhere on the way, so the recovery runs until it has
// come to an end once. Here it has written the snapshot with the new members
// and not dropped the log, which names the old ones.
func TestARecoveryCanBeRepeated(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 40)
	left := follower(t, voters)
	left.awaitState(t, written(40))
	loseTheOthers(t, voters, left)
	left.stop(t)

	halfWay := func(cfg Config, w *walsync.Writer) error {
		logs := newLogStore(w)
		first, _ := logs.FirstIndex()
		last, err := logs.LastIndex()
		if err != nil {
			return err
		}
		var entries []*hraft.Log
		for i := first; i <= last; i++ {
			var entry hraft.Log
			if err := logs.GetLog(i, &entry); err != nil {
				return err
			}
			entries = append(entries, &entry)
		}
		return errors.Join(left.goOnWith(left)(cfg, w), logs.StoreLogs(entries))
	}
	for i, interrupted := range []func(Config, *walsync.Writer) error{halfWay, halfWay, left.goOnWith(left)} {
		if err := left.offline(t, interrupted); err != nil {
			t.Fatalf("recovery %d: %v", i+1, err)
		}
	}
	left.idle = left.goOnWith(left)
	left.start(t)
	requireState(t, left.pebble, written(40), "after the last recovery")
	left.awaitVotes(t, map[string]bool{left.cfg.SelfID: true})
	write(t, voters, 41, 50)
	left.stop(t)
	left.start(t)
	requireState(t, left.pebble, written(50), "after the next start")
}

// Two of five voters are left, and their logs have gone different ways: one
// has writes of an old leader that nobody confirmed, the other what the group
// did after that leader. Both go on with each other, and the one whose log
// is of the later leadership decides, although it is the shorter one.
func TestWhoIsLeftAgreesOnTheLaterLog(t *testing.T) {
	voters := startVoters(t, 5, false)
	write(t, voters, 1, 20)
	old := leaderOf(t, voters)
	for _, v := range voters {
		v.awaitState(t, written(20))
	}
	rest := slices.DeleteFunc(slices.Clone(voters), func(v *raftVoter) bool { return v == old })
	for _, v := range rest {
		v.stop(t)
	}
	for i := range 5 {
		if err := old.Set(fmt.Appendf(nil, "codeq/unconfirmed/%d", i), []byte("x")); err == nil {
			t.Fatal("a leader without a quorum has confirmed a write")
		}
		if !old.IsLeader() {
			break
		}
	}
	ended, err := old.Stalled()
	if err != nil {
		t.Fatal(err)
	}
	old.stop(t)

	for _, v := range rest {
		v.start(t)
	}
	write(t, rest, 21, 21)
	later := rest[0]
	later.awaitState(t, written(21))
	for _, v := range rest {
		v.stop(t)
	}

	both := []*raftVoter{old, later}
	for _, v := range both {
		v.idle = v.goOnWith(both...)
		v.start(t)
	}
	if leader := leaderOf(t, both); leader != later {
		t.Errorf("%s leads, whose log ended in term %d", leader.cfg.SelfID, ended.Last.Term)
	}
	write(t, both, 22, 25)
	for _, v := range both {
		v.awaitState(t, written(25))
		v.awaitVotes(t, map[string]bool{old.cfg.SelfID: true, later.cfg.SelfID: true})
	}
}

// Two of three voters were given up for lost, and the third one has gone on
// alone. Then they start again with the data they had. They are a quorum of the
// group they know, so one of them leads, and sends its log to the third one as
// well, and a snapshot of its whole state once the log does not reach back far
// enough. The third one keeps what it has written. It does not tell the others in
// which term it is: they would go on from there, and it would have to follow them.
func TestTheLostDoNotOverwriteWhoIsLeft(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 20)
	left := follower(t, voters)
	left.awaitState(t, written(20))
	loseTheOthers(t, voters, left)
	left.stop(t)
	left.idle = left.goOnWith(left)
	left.start(t)
	write(t, []*raftVoter{left}, 21, 30)

	lost := left.others(voters)
	for _, v := range lost {
		v.cfg.TrailingLogs = 1
		v.start(t)
	}
	write(t, lost, 101, 120)
	left.stayApartFrom(t, lost)
	if err := leaderOf(t, lost).Snapshot(); err != nil {
		t.Fatal(err)
	}
	// An answer with a later term would end its leadership after the first one.
	wait.Until(t, wait.DefaultTimeout, "the leader of the lost to offer its snapshot a second time", func() bool { return left.network.snapshots(left.cfg.BindAddr) >= 2 })
	left.stayApartFrom(t, lost)
	if !left.leads() {
		t.Error("the voter that is left has lost its leadership")
	}
	requireState(t, left.pebble, written(30), "after the lost have come back")
	write(t, []*raftVoter{left}, 31, 35)
}

// stayApartFrom waits until a voter that has gone on without the lost was asked by
// them a few times, and fails when one of the lost has learned in which term it
// is.
func (v *raftVoter) stayApartFrom(t *testing.T, lost []*raftVoter) {
	t.Helper()
	learned := func() bool {
		return slices.ContainsFunc(lost, func(v *raftVoter) bool { return v.Progress().Term >= afterTheLoss })
	}
	v.awaitAsked(t, learned)
	if learned() {
		t.Fatalf("one of the lost has got the term of the group from %s", v.cfg.SelfID)
	}
}

// Four of five voters were given up for lost, and one of them was added again with
// an empty directory. The other three come back. They count that one as one of
// theirs. It hears none of them, neither while it is being added nor later.
func TestWhoWasAddedAgainDoesNotFollowTheLost(t *testing.T) {
	voters := startVoters(t, 5, false)
	write(t, voters, 1, 20)
	left, again, lost := voters[0], voters[1], voters[2:]
	left.awaitState(t, written(20))
	loseTheOthers(t, voters, left)
	left.stop(t)
	left.idle = left.goOnWith(left)
	left.start(t)
	write(t, []*raftVoter{left}, 21, 30)

	again.loseDisk(t)
	again.start(t)
	ctx := testContext(t)
	if _, err := left.AddNonvoter(ctx, again.cfg.SelfID, again.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	again.Admit(left.Progress().Term)
	again.awaitState(t, written(30))
	for _, v := range lost {
		v.start(t)
	}
	write(t, lost, 101, 120)
	again.stayApartFrom(t, lost)

	if err := again.Arrive(); err != nil {
		t.Fatal(err)
	}
	if _, err := left.AddVoter(ctx, again.cfg.SelfID, again.cfg.BindAddr, 0); err != nil {
		t.Fatal(err)
	}
	again.stayApartFrom(t, lost)
	both := []*raftVoter{left, again}
	write(t, both, 31, 40)

	again.stop(t)
	again.cfg.Waiting, again.cfg.Since = false, afterTheLoss // what its directory says by now
	again.start(t)
	again.stayApartFrom(t, lost)
	write(t, both, 41, 45)
	for _, v := range both {
		v.awaitState(t, written(45))
	}
}

// Three of five voters are lost, and the two that are left start again one after
// the other. The second one still has the members from before when the first one is
// back. It would elect that one, and its log would move on, so the first one waits.
func TestWhoIsLeftWaitsForTheOthers(t *testing.T) {
	voters := startVoters(t, 5, false)
	write(t, voters, 1, 20)
	second := leaderOf(t, voters)
	rest := second.others(voters)
	first, lost := rest[0], rest[1:]
	both := []*raftVoter{first, second}
	for _, v := range both {
		v.awaitState(t, written(20))
	}
	for _, v := range lost {
		v.stop(t)
	}
	// The second one was the leader and is one until it misses its majority.
	wait.Until(t, wait.DefaultTimeout, "the leader to give up", func() bool { return !second.leads() })
	goOn := func(v *raftVoter) {
		v.stop(t)
		v.idle, v.cfg.Waiting = v.goOnWith(both...), true
		v.start(t)
	}
	goOn(first)
	ends := second.Progress().LastIndex
	first.awaitAsked(t, func() bool { return anyLeads(both...) })
	if anyLeads(both...) || second.Progress().LastIndex != ends {
		t.Fatalf("the voter that has not gone on yet is at %+v, and its log ended at %d", second.Progress(), ends)
	}

	goOn(second)
	for _, v := range both {
		if err := v.Arrive(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, both, 21, 30)
	for _, v := range both {
		v.awaitState(t, written(30))
	}
}

// Three of six voters are left. One of them followed the last leader and has
// writes that the other two never got. Those two go on first, and in the terms
// from before one of them would lead in the very term of that leader. Their logs
// would then name the same entry when the third one comes, with something else in
// it.
func TestLogsThatWentDifferentWaysAreNotTakenForTheSame(t *testing.T) {
	voters := startVoters(t, 6, false)
	write(t, voters, 1, 20)
	for _, v := range voters {
		v.awaitState(t, written(20))
	}
	two, third, rest := voters[:2], voters[2], voters[2:]
	for _, v := range two {
		v.stop(t)
	}
	write(t, rest, 101, 120)
	atLeast := func(v *raftVoter) bool { return counter(v.pebble) == 120 }
	wait.Until(t, wait.DefaultTimeout, "the third voter to have the writes", func() bool { return atLeast(third) })
	for _, v := range rest[1:] {
		v.stop(t)
	}
	ended, err := third.Stalled()
	if err != nil {
		t.Fatal(err)
	}
	third.stop(t)

	for _, v := range two {
		goOn := v.goOnWith(voters[:3]...)
		v.idle = func(cfg Config, w *walsync.Writer) error {
			return errors.Join(raiseTerm(newStableStore(w), ended.Last.Term-1), goOn(cfg, w))
		}
		v.start(t)
	}
	write(t, two, 21, 60)
	if last := leaderOf(t, two).Progress().LastIndex; last <= ended.Last.Index {
		t.Fatalf("the log ends at %d, before the one of the third voter at %d", last, ended.Last.Index)
	}
	third.idle = third.goOnWith(voters[:3]...)
	third.start(t)
	third.awaitState(t, written(60))
	write(t, voters[:3], 61, 65)
	for _, v := range voters[:3] {
		v.awaitState(t, written(65))
	}
}

// Raft finds the members of a group in the last entry that changes them, or in the
// newest snapshot. So does whoever looks while the group is not open.
func TestWhatIsStoredOfAGroup(t *testing.T) {
	voters := startVoters(t, 1, false)
	v := voters[0]
	write(t, voters, 1, 5)
	ctx := testContext(t)
	for i, id := range []string{"n2", "n3", "n4"} {
		if _, err := v.AddNonvoter(ctx, id, "voter-"+id, 0); err != nil {
			t.Fatal(err)
		}
		write(t, voters, 6+i, 6+i)
		if i == 1 {
			if err := v.Snapshot(); err != nil {
				t.Fatal(err)
			}
		}
		open, err := v.Stalled()
		if err != nil {
			t.Fatal(err)
		}
		v.stop(t)
		err = v.offline(t, func(cfg Config, w *walsync.Writer) error {
			stored, err := Stored(cfg, w)
			if err == nil && (stored.Last != open.Last || !slices.Equal(stored.Servers, open.Servers) || len(stored.Servers) != i+2) {
				t.Errorf("with %s: stored is %+v, and the open group had %+v", id, stored, open)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		v.start(t)
		leaderOf(t, voters)
	}
}

// The log goes once the state is saved, so a state that lacks an entry stops
// the recovery before it changes anything.
func TestARecoveryStopsAtAnEntryItCannotApply(t *testing.T) {
	voters := startVoters(t, 1, false)
	write(t, voters, 1, 10)
	v := voters[0]
	last, err := v.Stalled()
	if err != nil {
		t.Fatal(err)
	}
	v.stop(t)
	broken := membership.Entry{Index: last.Last.Index + 1, Term: last.Last.Term}
	err = v.offline(t, func(cfg Config, w *walsync.Writer) error {
		entry := &hraft.Log{Index: broken.Index, Term: broken.Term, Type: hraft.LogCommand, Data: []byte("no batch")}
		return errors.Join(newLogStore(w).StoreLog(entry), v.goOnWith(v)(cfg, w))
	})
	if err == nil || !strings.Contains(err.Error(), "fsm apply") {
		t.Fatalf("a recovery that cannot apply an entry ended with %v", err)
	}
	err = v.offline(t, func(cfg Config, w *walsync.Writer) error {
		files, err := openFiles(cfg, w)
		if err != nil {
			return err
		}
		if snapshot, err := newestSnapshot(files.snaps); err != nil || snapshot != (entryID{}) {
			t.Errorf("it left a snapshot of entry %+v (%v)", snapshot, err)
		}
		if stored, err := Stored(cfg, w); err != nil || stored.Last != broken {
			t.Errorf("the log ends at %+v (%v), want all of it up to %+v", stored.Last, err, broken)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The guard judges what the recovery takes from the log, as it does for a group
// that runs.
func TestARecoveryAsksTheGuard(t *testing.T) {
	voters := startVoters(t, 1, false)
	write(t, voters, 1, 5)
	v := voters[0]
	v.stop(t)
	key, refusal := []byte("codeq/a"), errors.New("too new for this node")
	var applied []string
	recoverWith := func(accept error) error {
		return v.offline(t, func(cfg Config, w *walsync.Writer) error {
			cfg.Guard = &KeyGuard{Key: key, Accept: func([]byte) error { return accept }, Refused: func(error) {}, Applied: func(value []byte) {
				applied = append(applied, string(value))
			}}
			return v.goOnWith(v)(cfg, w)
		})
	}
	err := v.offline(t, func(cfg Config, w *walsync.Writer) error {
		stored, err := Stored(cfg, w)
		if err != nil {
			return err
		}
		b := w.DB().NewBatch()
		defer b.Close()
		entry := &hraft.Log{Index: stored.Last.Index + 1, Term: stored.Last.Term, Type: hraft.LogCommand, Extensions: []byte("7")}
		if err := b.Set(key, entry.Extensions, nil); err != nil {
			return err
		}
		entry.Data = b.Repr()
		return newLogStore(w).StoreLog(entry)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverWith(refusal); !errors.Is(err, refusal) || len(applied) != 0 {
		t.Fatalf("a value the guard refuses: %v, applied %q", err, applied)
	}
	if err := recoverWith(nil); err != nil || !slices.Equal(applied, []string{"7"}) {
		t.Fatalf("a value the guard accepts: %v, applied %q", err, applied)
	}
}

// There is nothing to go on from in an empty directory, and a group needs a
// voter.
func TestWhatCannotBeRecovered(t *testing.T) {
	t.Parallel()
	v := &raftVoter{network: &memoryNetwork{}, cfg: Config{Path: t.TempDir(), SelfID: "n1", BindAddr: "voter-1"}}
	if err := v.offline(t, v.goOnWith(v)); err == nil || !strings.Contains(err.Error(), "no initial state") {
		t.Errorf("an empty directory: %v", err)
	}
	if err := v.offline(t, v.goOnWith()); err == nil {
		t.Error("a group without members was recovered")
	}
}
