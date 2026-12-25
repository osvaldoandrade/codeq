package pebble

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// raftVoter is one in-process Raft voter whose state machine a test can stop:
// apply holds it before the next entry, as a slow disk would, while the voter
// goes on voting, accepting log entries and winning elections.
type raftVoter struct {
	*voter
	id     string
	owner  *raftpkg.DB
	acc    *raftpkg.MuxAcceptor
	apply  hold.Gate
	closed bool
}

func (v *raftVoter) close() {
	if v.closed {
		return
	}
	v.closed = true
	v.apply.Open()
	_ = v.owner.Close()
	_ = v.db.Close()
	_ = v.acc.Close()
}

// openRaftVoters starts a group of n voters on loopback.
func openRaftVoters(t *testing.T, ctx context.Context, n int) []*raftVoter {
	t.Helper()
	voters := make([]*raftVoter, n)
	peers := map[string]string{}
	for i := range voters {
		acc, err := raftpkg.NewMuxAcceptor("127.0.0.1:0", io.Discard)
		if err != nil {
			t.Fatalf("listener: %v", err)
		}
		voters[i] = &raftVoter{id: fmt.Sprintf("voter-%d", i), acc: acc}
		peers[voters[i].id] = acc.Addr().String()
	}
	for _, v := range voters {
		dir := filepath.Join(t.TempDir(), v.id)
		db, err := Open(Options{Path: filepath.Join(dir, "state")})
		if err != nil {
			t.Fatal(err)
		}
		layer, err := v.acc.RegisterGroup(0)
		if err != nil {
			t.Fatal(err)
		}
		v.owner, err = raftpkg.OpenWithPebble(ctx, raftpkg.Config{
			Path: dir, SelfID: v.id, BindAddr: peers[v.id], Bootstrap: true, PeerAddrs: peers, StreamLayer: layer,
			HeartbeatMS: 200, ElectionMS: 200, LeaderLeaseMS: 100, CommitMS: 10, ApplyTimeout: 5 * time.Second,
			BeforeApply: func(uint64) { v.apply.Wait() },
		}, db.Writer())
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		db.AttachReplicator(v.owner)
		v.voter = serveVoter(db)
		t.Cleanup(v.close)
	}
	return voters
}

// raftLeader waits until exactly one open voter leads and returns it and the
// other open ones.
func raftLeader(t *testing.T, voters []*raftVoter) (*raftVoter, []*raftVoter) {
	t.Helper()
	var leader *raftVoter
	var others []*raftVoter
	wait.Until(t, wait.DefaultTimeout, "a leader", func() bool {
		leader, others = nil, nil
		for _, v := range voters {
			switch {
			case v.closed:
			case leader == nil && v.owner.IsLeader():
				leader = v
			default:
				others = append(others, v)
			}
		}
		return leader != nil
	})
	return leader, others
}

// scanCounter counts the due scans a schedule runner has completed.
type scanCounter struct {
	*ScheduleStore
	scans atomic.Int64
}

func (s *scanCounter) Due(ctx context.Context, now time.Time) ([]schedule.Schedule, error) {
	due, err := s.ScheduleStore.Due(ctx, now)
	if err == nil {
		s.scans.Add(1)
	}
	return due, err
}

// runSchedules starts the voter's schedule runner on a clock that stands
// still, so the only slot that can be due is the one before now. stop ends it,
// and has to be called before the voter's store closes.
func (v *raftVoter) runSchedules(ctx context.Context, now time.Time) (scans *scanCounter, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	store := &scanCounter{ScheduleStore: v.schedules}
	ended := schedules.NewRunner(store, v.scheduler, schedules.ParseCron, schedules.RunnerOptions{
		Interval: 5 * time.Millisecond, LeaderGate: v.owner.IsLeader, Now: func() time.Time { return now },
	}).Start(ctx)
	return store, func() { cancel(); ended() }
}

// The old leader acknowledges creates and fires the slot of a schedule, and dies.
// The next leader is elected while its state machine has applied none of it:
// it leads, and everything it could decide from its store would be decided
// wrong. Clients repeat their creates and the schedule runner ticks at that
// moment. Each create must return the acknowledged task, and the slot must
// not fire again (#814).
func TestRaftNewLeaderAnswersWhatItsPredecessorAcknowledged(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	voters := openRaftVoters(t, ctx, 3)
	old, followers := raftLeader(t, voters)
	const scheduled = "SCHEDULED"
	start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	afterSlot := start.Add(time.Minute + time.Second)
	if _, _, err := old.schedules.Upsert(ctx, mustSchedule(t, gateTenant, "tick", schedule.Spec{Command: scheduled}, start)); err != nil {
		t.Fatal(err)
	}
	old.create(t, "warm-up")
	for _, v := range followers {
		wait.Until(t, wait.DefaultTimeout, v.id+" to apply the first create", func() bool {
			_, err := v.tasks.Get(ctx, "warm-up")
			return err == nil
		})
		v.apply.Close()
	}

	// create sends the same three creates to whichever voter it is given.
	create := map[string]func(v *raftVoter) (*domain.Task, error){
		"task ID": func(v *raftVoter) (*domain.Task, error) {
			return v.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, "", "", "t1", time.Time{}, gateTenant)
		},
		"idempotency key": func(v *raftVoter) (*domain.Task, error) {
			return v.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, "order-1", "", "", time.Time{}, gateTenant)
		},
		"deduplication key": func(v *raftVoter) (*domain.Task, error) {
			return v.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, "", "channel-7", "", time.Time{}, gateTenant)
		},
	}
	acked := map[string]*domain.Task{}
	for by, send := range create {
		task, err := send(old)
		if err != nil {
			t.Fatalf("create by %s: %v", by, err)
		}
		acked[by] = task
	}
	_, stopOld := old.runSchedules(ctx, afterSlot)
	wait.Until(t, wait.DefaultTimeout, "the first slot to fire", func() bool {
		sc, err := old.schedules.Get(ctx, gateTenant, "tick")
		return err == nil && sc.LastTaskID != ""
	})
	stopOld()
	old.close()

	next, _ := raftLeader(t, voters)
	wait.Until(t, wait.DefaultTimeout, "the new leader's state machine to be held", func() bool { return next.apply.Waiting() == 1 })
	if _, err := next.tasks.Get(ctx, "t1"); err == nil {
		t.Fatal("the new leader already applied the creates; the test proves nothing")
	}
	runner, stopNext := next.runSchedules(ctx, afterSlot)
	defer stopNext()
	type answer struct {
		by   string
		task *domain.Task
		err  error
	}
	answers := make(chan answer, len(create))
	for by, send := range create {
		go func() {
			task, err := send(next)
			answers <- answer{by, task, err}
		}()
	}
	// Nothing can be answered while the store is behind. The wait gives a
	// server that reads too early the time to do it; one that does not passes
	// however long it is.
	if wait.Poll(200*time.Millisecond, func() bool { return len(answers) > 0 || runner.scans.Load() > 0 }) {
		t.Error("the new leader answered from a store it had not brought up to date")
	}
	for _, v := range followers {
		v.apply.Open()
	}
	for range create {
		a := <-answers
		if a.err != nil {
			t.Errorf("repeated create by %s: %v", a.by, a.err)
			continue
		}
		if want := acked[a.by]; a.task.ID != want.ID || !a.task.CreatedAt.Equal(want.CreatedAt) {
			t.Errorf("repeated create by %s: task %s created at %s, want the acknowledged task %s created at %s",
				a.by, a.task.ID, a.task.CreatedAt, want.ID, want.CreatedAt)
		}
	}
	wait.Until(t, wait.DefaultTimeout, "the new leader to look for due schedules", func() bool { return runner.scans.Load() >= 3 })

	// Whoever holds the last create holds everything before it.
	if _, _, err := next.tasks.EnqueueNamed(ctx, "last", "LAST", `{}`, 0, "", 3, time.Time{}, gateTenant); err != nil {
		t.Fatal(err)
	}
	for _, v := range followers {
		wait.Until(t, wait.DefaultTimeout, v.id+" to apply the last create", func() bool {
			_, err := v.tasks.Get(ctx, "last")
			return err == nil
		})
		stats, err := v.tasks.QueueStats(ctx, gateCommand, gateTenant)
		if err != nil || stats.Ready != int64(len(create))+1 {
			t.Errorf("%s holds %+v (err=%v), want the warm-up task and one task per create", v.id, stats, err)
		}
		if stats, err = v.tasks.QueueStats(ctx, scheduled, gateTenant); err != nil || stats.Ready != 1 {
			t.Errorf("%s holds %+v (err=%v), want one task for the one slot that fired", v.id, stats, err)
		}
	}
}
