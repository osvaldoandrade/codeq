package raft

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// capture takes a view, checks that it shows want and closes it again. A store
// cannot be closed under a view.
func capture(t *testing.T, v *raftVoter, want state) (index, term uint64) {
	t.Helper()
	c, err := v.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.State.Close() }()
	requireState(t, c.State, want, "in the view")
	return c.Index, c.Term
}

// writeOf returns which write (see numbered) an entry of the log makes.
func writeOf(t *testing.T, v *raftVoter, index uint64) (int, uint64) {
	t.Helper()
	var entry hraft.Log
	if err := v.fsm.log.GetLog(index, &entry); err != nil {
		t.Fatalf("log entry %d: %v", index, err)
	}
	db, err := pebbledb.Open("", &pebbledb.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	b := db.NewBatch()
	if err := errors.Join(b.SetRepr(append([]byte(nil), entry.Data...)), b.Commit(pebbledb.NoSync)); err != nil {
		t.Fatal(err)
	}
	return counter(db), entry.Term
}

// A view taken while the group writes shows every write that was acknowledged
// before, nothing of one that is half done, and says which entry of the log it
// goes up to. That holds as well for entries that share a commit, because Raft
// has handed them over together.
func TestCaptureShowsTheStateAfterOneEntry(t *testing.T) {
	t.Run("one write at a time", func(t *testing.T) {
		voters := startVoters(t, 3, false)
		captureDuring(t, voters, 1, func(i int) error { write(t, voters, i, i); return nil })
	})
	t.Run("many at once", func(t *testing.T) {
		voters := startVoters(t, 1, false)
		captureDuring(t, voters, 64, func(first int) error { return voters[0].writeTogether(first, 64) })
		// Entries of one commit find the same state before them.
		if _, seen := voters[0].sinceStart(); len(slices.Compact(slices.Clone(seen))) == len(seen) {
			t.Errorf("%d entries, and none shared a commit", len(seen))
		}
	})
}

// writeTogether makes n writes, and proposes each before it knows of the ones
// before. Their order is safe in a group of one, which has no other leader.
func (v *raftVoter) writeTogether(first, n int) error {
	proposed := make([]hraft.ApplyFuture, n)
	for i := range proposed {
		b := v.Batch()
		err := numbered(b, first+i)
		proposed[i] = v.raft.Apply(bytes.Clone(b.Repr()), time.Minute)
		if err := errors.Join(err, b.Close()); err != nil {
			return err
		}
	}
	var err error
	for _, p := range proposed {
		err = errors.Join(err, applyResult(p))
	}
	return err
}

// captureDuring takes views while the group writes. more makes the next n writes,
// and returns when they are acknowledged.
func captureDuring(t *testing.T, voters []*raftVoter, n int, more func(first int) error) {
	t.Helper()
	leader := leaderOf(t, voters)
	var acknowledged atomic.Int64
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for i := 1; ; i += n {
			select {
			case <-stop:
				return
			default:
			}
			if err := more(i); err != nil {
				t.Errorf("%d writes from %d on: %v", n, i, err)
				return
			}
			acknowledged.Store(int64(i + n - 1))
		}
	})
	defer writer.Wait()
	defer close(stop)

	seen := 0
	for range 20 {
		before := int(acknowledged.Load())
		c, err := leader.Capture(context.Background())
		if errors.Is(err, domain.ErrLeaderUnavailable) { // the machine is slow and another node leads now
			leader = leaderOf(t, voters)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got := counter(c.State)
		if got < before {
			t.Errorf("write %d was acknowledged and the view ends with %d", before, got)
		}
		want := written(got)
		if got == 0 { // the view is from before the first write
			want = state{}
		}
		requireState(t, c.State, want, "in the view")
		if got > 0 {
			if n, term := writeOf(t, leader, c.Index); n != got || term != c.Term {
				t.Errorf("the view ends with write %d and names entry %d of term %d, which is write %d of term %d", got, c.Index, c.Term, n, term)
			}
			seen++
		}
		if err := c.State.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if seen == 0 {
		t.Fatal("no view had a write in it")
	}
}

func TestCaptureNeedsTheLeader(t *testing.T) {
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 1)
	leader := leaderOf(t, voters)
	for _, v := range voters {
		if v == leader {
			continue
		}
		if c, err := v.Capture(context.Background()); !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Fatalf("a follower captured %+v, %v", c, err)
		}
	}
	// A node that lost the lead and won it back may have got another state in
	// between.
	view := leader.pebble.NewSnapshot()
	defer func() { _ = view.Close() }()
	if _, err := leader.vouch(view, entryID{}, leader.LeadershipEpoch()-1); !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Fatalf("a view from an earlier term is vouched for: %v", err)
	}
}

func TestAStateInDoubtIsNotCaptured(t *testing.T) {
	voters := startVoters(t, 1, false)
	write(t, voters, 1, 3)
	v := leaderOf(t, voters)
	// What cutLog does when entries that were applied leave the log.
	if err := v.fsm.cutLog(1, 3); err != nil {
		t.Fatal(err)
	}
	if c, err := v.Capture(context.Background()); !errors.Is(err, ErrStateInDoubt) {
		t.Fatalf("Capture = %+v, %v", c, err)
	}
	// The next start builds the state again.
	v.stop(t)
	v.start(t)
	leaderOf(t, voters)
	capture(t, v, written(3))
}

func TestCaptureOfAStateWithoutARecord(t *testing.T) {
	voters := startVoters(t, 1, false)
	v := leaderOf(t, voters)
	if index, term := capture(t, v, state{}); index != 0 || term != 0 {
		t.Fatalf("nothing was written and the view goes up to entry %d of term %d", index, term)
	}
	write(t, voters, 1, 5)
	last, _ := capture(t, v, written(5))
	if err := v.raft.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	v.stop(t)
	// Somebody opens the store in between, so the record does not count and the
	// state comes from the snapshot.
	db, err := pebbledb.Open(v.statePath(), &pebbledb.Options{Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	v.start(t)
	leaderOf(t, voters)
	index, term := capture(t, v, written(5))
	snapshot, err := newestSnapshot(v.fsm.snapshots)
	if err != nil {
		t.Fatal(err)
	}
	if v.StartPoint().Replay == "" || index != snapshot.index || term != snapshot.term || index < last {
		t.Fatalf("started at %+v, the view goes up to entry %d of term %d and the snapshot is %+v", v.StartPoint(), index, term, snapshot)
	}
}
