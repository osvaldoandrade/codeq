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

// goOnWith makes the voter go on with these voters when it starts the next time.
func (v *raftVoter) goOnWith(voters ...*raftVoter) func(cfg Config, w *walsync.Writer) error {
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
				if last, err := LastEntry(cfg, w); err != nil || last != alone.Last {
					t.Errorf("the log ends at %+v (%v) and ended at %+v before", last, err, alone.Last)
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
		if end, err := LastEntry(cfg, w); err != nil || end != broken {
			t.Errorf("the log ends at %+v (%v), want all of it up to %+v", end, err, broken)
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
		last, err := LastEntry(cfg, w)
		if err != nil {
			return err
		}
		b := w.DB().NewBatch()
		defer b.Close()
		entry := &hraft.Log{Index: last.Index + 1, Term: last.Term, Type: hraft.LogCommand, Extensions: []byte("7")}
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
