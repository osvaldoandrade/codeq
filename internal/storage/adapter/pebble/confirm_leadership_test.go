package pebble

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// leadingVoter is a voter that leads a group of several, with its barrier
// behind it.
func leadingVoter(t *testing.T) *voter {
	t.Helper()
	v := newVoter(t, &replicatedLog{})
	v.lead(1)
	if err := v.db.RequireCurrentLeader(context.Background()); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v *voter) write(t *testing.T, key string) {
	t.Helper()
	if err := v.db.Set([]byte("codeq/test/"+key), []byte("x")); err != nil {
		t.Fatalf("write %s: %v", key, err)
	}
}

// refusedAsNotLeader reports whether err is what a node answers that does not
// lead: nothing was written, and the request may go to another node.
func refusedAsNotLeader(err error) bool {
	var hint domain.LeaderHint
	return errors.As(err, &hint) && errors.Is(err, domain.ErrLeaderUnavailable) && !errors.Is(err, domain.ErrOutcomeUnknown)
}

func TestConfirmLeadership_ACommitThatBeganLaterConfirms(t *testing.T) {
	v := leadingVoter(t)
	ctx := context.Background()
	v.write(t, "before")
	since := v.db.LeadershipMark()
	if !since.Leads || since.Term != 1 {
		t.Fatalf("the mark of a leader in term 1: %+v", since)
	}

	// The commit before the mark says nothing about the time after it.
	if err := v.db.ConfirmLeadership(ctx, since); err != nil {
		t.Fatal(err)
	}
	if got := v.repl.rounds.Load(); got != 1 {
		t.Fatalf("the voter asked %d times, want once: no commit began after the mark", got)
	}

	// A commit that began after the mark has asked a majority already.
	since = v.db.LeadershipMark()
	v.write(t, "after")
	if err := v.db.ConfirmLeadership(ctx, since); err != nil {
		t.Fatal(err)
	}
	if got := v.repl.rounds.Load(); got != 1 {
		t.Fatalf("the voter asked %d times, want no second time: a commit confirmed it", got)
	}

	// The round counts for everybody who came in before it began.
	earlier := v.db.LeadershipMark()
	later := v.db.LeadershipMark()
	if err := v.db.ConfirmLeadership(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err := v.db.ConfirmLeadership(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	if got := v.repl.rounds.Load(); got != 2 {
		t.Fatalf("the voter asked %d times, want twice in all", got)
	}
}

func TestConfirmLeadership_AFailedCommitConfirmsNothing(t *testing.T) {
	v := leadingVoter(t)
	since := v.db.LeadershipMark()
	v.repl.deposed.Store(true)
	if err := v.db.Set([]byte("codeq/test/k"), []byte("x")); err == nil {
		t.Fatal("the others took the write of a leader they have replaced")
	}
	if err := v.db.ConfirmLeadership(context.Background(), since); !refusedAsNotLeader(err) {
		t.Fatalf("after a write that failed: %v, want the refusal of a node that does not lead", err)
	}
}

// The others have elected another leader, and this one has not heard of it:
// it passes its own gate, and a majority tells it.
func TestConfirmLeadership_ALeaderThatWasReplacedIsRefused(t *testing.T) {
	v := leadingVoter(t)
	ctx, req := leadership.Begin(context.Background(), []leadership.Group{v.db})
	v.repl.deposed.Store(true)
	if err := v.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatalf("the gate of a node that takes itself for the leader: %v", err)
	}
	err := req.Confirm(ctx)
	if !refusedAsNotLeader(err) {
		t.Fatalf("the answer of a replaced leader: %v, want the refusal of a node that does not lead", err)
	}
	if again := req.Confirm(ctx); !errors.Is(again, err) {
		t.Fatalf("the request was refused with %v and then with %v", err, again)
	}
	if got := v.repl.rounds.Load(); got != 1 {
		t.Fatalf("the voter asked %d times for one request, want once", got)
	}
}

// A leadership that was lost and won back is another one: what was read in
// between is not covered by a confirmation of the new one.
func TestConfirmLeadership_AnotherTermConfirmsNothing(t *testing.T) {
	v := leadingVoter(t)
	ctx := context.Background()
	since := v.db.LeadershipMark()
	v.repl.leading.Store(false)
	v.lead(2)
	if err := v.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	v.write(t, "in-the-next-term")
	if err := v.db.ConfirmLeadership(ctx, since); !refusedAsNotLeader(err) {
		t.Fatalf("a mark of term 1 in term 2: %v, want a refusal", err)
	}
	if got := v.repl.rounds.Load(); got != 0 {
		t.Fatalf("the voter asked %d times about a leadership it no longer holds", got)
	}
}

// The node loses the leadership and wins it back while a caller is in the
// middle of the check, and commits in the new leadership. That commit says
// nothing about the leadership of the caller's mark, whose term the caller
// has just read and found unchanged.
func TestConfirmLeadership_ACommitOfALaterTermDuringTheCheck(t *testing.T) {
	v := leadingVoter(t)
	since := v.db.LeadershipMark()
	var once sync.Once
	v.repl.afterEpoch = func() {
		once.Do(func() {
			v.repl.afterEpoch = nil
			v.lead(2)
			v.write(t, "in-the-next-term")
		})
	}
	if err := v.db.ConfirmLeadership(context.Background(), since); !refusedAsNotLeader(err) {
		t.Fatalf("a mark of term 1, confirmed by a commit of term 2: %v", err)
	}
}

// The node hands the leadership over when a majority has taken the write of a
// request, before the request even hears of its write. The write is the word
// of that majority for the request and stays it, so the request is not given
// to the new leader to be done again. A request that came in after the write
// has nobody's word.
func TestConfirmLeadership_AWriteConfirmsAlsoAfterItsLeadership(t *testing.T) {
	v := leadingVoter(t)
	ctx := context.Background()
	wrote := v.db.LeadershipMark()
	var idle leadership.Mark
	v.repl.afterWrite = func() {
		idle = v.db.LeadershipMark()
		v.repl.leading.Store(false)
		v.repl.epoch.Store(2)
	}
	v.write(t, "then-handed-over")
	v.repl.afterWrite = nil

	check := func(when string) {
		t.Helper()
		if err := v.db.ConfirmLeadership(ctx, wrote); err != nil {
			t.Fatalf("%s, the request that wrote: %v", when, err)
		}
		if err := v.db.ConfirmLeadership(ctx, idle); !refusedAsNotLeader(err) {
			t.Fatalf("%s, a request that came in after the write and wrote nothing: %v, want a refusal", when, err)
		}
		if got := v.repl.rounds.Load(); got != 0 {
			t.Fatalf("%s the voter asked %d times about a leadership it no longer holds", when, got)
		}
	}
	check("on the node that has handed over")

	// The node wins the leadership back and writes. That is the word of a
	// majority about the new leadership, and changes nothing about the old.
	v.lead(3)
	if err := v.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	v.write(t, "in-the-next-leadership")
	check("after a write of the next leadership")

	// The store keeps the word of one leadership that is over, not of two. A
	// request that is still not answered then is asked again.
	v.repl.leading.Store(false)
	v.lead(5)
	if err := v.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	v.write(t, "in-the-one-after")
	if err := v.db.ConfirmLeadership(ctx, wrote); !refusedAsNotLeader(err) {
		t.Fatalf("two leaderships later: %v, want a refusal", err)
	}
}

// A write that comes back after a later leadership has written is too late
// to be kept, and never counts for that later one.
func TestConfirmations_TheWordOfAnEarlierLeadershipComesLate(t *testing.T) {
	var c confirmations
	mark := func(term uint64) leadership.Mark {
		return leadership.Mark{Term: term, Number: c.begun.Load(), Leads: true}
	}
	early, late := mark(1), c.begin()
	inTwo := mark(2)
	c.succeeded(2, c.begin())
	c.succeeded(1, late)
	if c.since(early) {
		t.Error("a write of term 1 that came back after one of term 2 was kept")
	}
	if !c.since(inTwo) {
		t.Error("the write of term 2 does not confirm a mark of term 2 from before it")
	}
	if after := mark(2); c.since(after) {
		t.Error("a mark from after the last write is confirmed")
	}
	c.succeeded(0, c.begin())
	if after := mark(0); c.since(after) || c.since(mark(2)) {
		t.Error("a write in no leadership confirmed something")
	}
}

// A request that has written what it answers with keeps its answer, whatever
// becomes of the leadership before the answer is sent. One that only read is
// refused.
func TestARequestThatStoredItsAnswerIsNotRefused(t *testing.T) {
	limits := coretask.Limits{MaxAttempts: 5}
	begin := func(v *voter) (context.Context, *leadership.Request) {
		return leadership.Begin(context.Background(), []leadership.Group{v.db})
	}
	// lose ends the leadership, as the others see it, right after the
	// operation and before its answer is confirmed.
	lose := func(v *voter) {
		v.repl.deposed.Store(true)
		v.repl.epoch.Store(v.repl.epoch.Load() + 1)
	}
	writes := map[string]func(ctx context.Context, v *voter, id string) error{
		"a create": func(ctx context.Context, v *voter, _ string) error {
			_, _, err := v.tasks.EnqueueNamed(ctx, "a-new-task", gateCommand, `{}`, 0, "", 3, time.Time{}, gateTenant)
			return err
		},
		"a nack": func(ctx context.Context, v *voter, id string) error {
			_, err := v.tasks.Nack(ctx, id, gateWorker, gateTenant, coretask.Nack{DelaySeconds: 1}, limits)
			return err
		},
		"a deferral": func(ctx context.Context, v *voter, id string) error {
			_, err := v.tasks.Defer(ctx, id, gateWorker, gateTenant, coretask.Deferral{DelaySeconds: 1}, limits)
			return err
		},
		"a heartbeat": func(ctx context.Context, v *voter, id string) error {
			_, err := v.tasks.Heartbeat(ctx, id, gateWorker, gateTenant, 30)
			return err
		},
		"a progress report": func(ctx context.Context, v *voter, id string) error {
			_, err := v.tasks.Progress(ctx, id, gateWorker, gateTenant, []byte(`{"done":1}`))
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			v := leadingVoter(t)
			held := v.create(t, "held")
			v.claim(t, gateWorker)
			ctx, req := begin(v)
			if err := write(ctx, v, held.ID); err != nil {
				t.Fatal(err)
			}
			lose(v)
			if err := req.Confirm(ctx); err != nil {
				t.Fatalf("%s that is in the store was refused: %v", name, err)
			}
			if got := v.repl.rounds.Load(); got != 0 {
				t.Fatalf("the voter asked %d times about %s that it had written", got, name)
			}
		})
	}
	t.Run("the deletion and the requeue of a dead letter", func(t *testing.T) {
		v := leadingVoter(t)
		for _, id := range []string{"to-requeue", "to-delete"} {
			v.create(t, id)
			v.claim(t, gateWorker)
			if _, err := v.tasks.Nack(context.Background(), id, gateWorker, gateTenant, coretask.Nack{NotRetryable: true}, limits); err != nil {
				t.Fatal(err)
			}
		}
		ctx, requeued := begin(v)
		if _, err := v.tasks.RequeueDLQTask(ctx, "to-requeue"); err != nil {
			t.Fatal(err)
		}
		ctx, deleted := begin(v)
		if err := v.tasks.DeleteTask(ctx, "to-delete"); err != nil {
			t.Fatal(err)
		}
		lose(v)
		for name, req := range map[string]*leadership.Request{"the requeue": requeued, "the deletion": deleted} {
			if err := req.Confirm(context.Background()); err != nil {
				t.Fatalf("%s that is in the store was refused: %v", name, err)
			}
		}
	})
	t.Run("a replay writes nothing", func(t *testing.T) {
		v := leadingVoter(t)
		v.create(t, "named")
		ctx, req := begin(v)
		if _, _, err := v.tasks.EnqueueNamed(ctx, "named", gateCommand, `{}`, 0, "", 3, time.Time{}, gateTenant); err != nil {
			t.Fatal(err)
		}
		lose(v)
		if err := req.Confirm(ctx); !refusedAsNotLeader(err) {
			t.Fatalf("the replay of a task ID by a node that was replaced: %v, want a refusal", err)
		}
	})
	t.Run("a refusal writes nothing", func(t *testing.T) {
		v := leadingVoter(t)
		ctx, req := begin(v)
		if _, err := v.tasks.Heartbeat(ctx, "no-such-task", gateWorker, gateTenant, 30); !errors.Is(err, domain.ErrTaskNotFound) {
			t.Fatalf("a heartbeat for a task that is not there: %v", err)
		}
		lose(v)
		if err := req.Confirm(ctx); !refusedAsNotLeader(err) {
			t.Fatalf("task_not_found from a node that was replaced: %v, want a refusal", err)
		}
	})
}

func TestConfirmLeadership_NobodyToAsk(t *testing.T) {
	ctx := context.Background()
	t.Run("the only voter", func(t *testing.T) {
		v := leadingVoter(t)
		v.repl.alone.Store(true)
		if err := v.db.ConfirmLeadership(ctx, v.db.LeadershipMark()); err != nil {
			t.Fatal(err)
		}
		if got := v.repl.rounds.Load(); got != 0 {
			t.Fatalf("the only voter asked %d times", got)
		}
	})
	t.Run("without Raft", func(t *testing.T) {
		db := openTestDB(t)
		since := db.LeadershipMark()
		if since.Leads {
			t.Fatalf("a store without Raft has a leadership: %+v", since)
		}
		if err := db.ConfirmLeadership(ctx, since); err != nil {
			t.Fatal(err)
		}
		// Its gate notes nothing either, so a request asks nobody.
		ctx, req := leadership.Begin(ctx, []leadership.Group{db})
		if err := db.RequireCurrentLeader(ctx); err != nil {
			t.Fatal(err)
		}
		if err := req.Confirm(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a follower", func(t *testing.T) {
		v := newVoter(t, &replicatedLog{})
		since := v.db.LeadershipMark()
		if since.Leads {
			t.Fatalf("a follower has a leadership: %+v", since)
		}
		if err := v.db.ConfirmLeadership(ctx, since); !refusedAsNotLeader(err) {
			t.Fatalf("a follower: %v, want a refusal", err)
		}
		if got := v.repl.rounds.Load(); got != 0 {
			t.Fatalf("a follower asked %d times", got)
		}
	})
}

// held makes the voter's rounds wait until the test lets them go on, and
// tells the test when one has begun.
type heldRounds struct {
	began chan struct{}
	goOn  chan struct{}
}

func holdRounds(v *voter) *heldRounds {
	h := &heldRounds{began: make(chan struct{}, 64), goOn: make(chan struct{})}
	v.repl.onConfirm = func() {
		h.began <- struct{}{}
		<-h.goOn
	}
	return h
}

func (h *heldRounds) awaitBegin(t *testing.T) {
	t.Helper()
	select {
	case <-h.began:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("no round has begun")
	}
}

// waiters returns how many callers wait for the running round and for the
// next one.
func (c *confirmations) waiters() (running, next int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running != nil {
		running = c.running.waiters
	}
	if c.next != nil {
		next = c.next.waiters
	}
	return running, next
}

// Everybody who waits at the same time shares one round. A caller that came in
// while a round was asking gets nothing from it: its answers may be from
// before the caller came, so it waits for the next one, with all the others
// that came in meanwhile.
func TestConfirmLeadership_CallersShareARound(t *testing.T) {
	const callers = 64
	v := leadingVoter(t)
	held := holdRounds(v)
	ctx := context.Background()

	answers := make(chan error, 3*callers)
	ask := func(since leadership.Mark) { answers <- v.db.ConfirmLeadership(ctx, since) }
	first := v.db.LeadershipMark()
	for range callers {
		go ask(first)
	}
	held.awaitBegin(t)
	// These came in before the round began and reach it only now.
	wait.Until(t, wait.DefaultTimeout, "the first callers to wait", func() bool {
		running, _ := v.db.confirmed.waiters()
		return running == callers
	})
	// These come in while it asks.
	second := v.db.LeadershipMark()
	for range callers {
		go ask(second)
	}
	wait.Until(t, wait.DefaultTimeout, "the later callers to wait for the next round", func() bool {
		running, next := v.db.confirmed.waiters()
		return running == callers && next == callers
	})
	close(held.goOn)
	for range 2 * callers {
		if err := <-answers; err != nil {
			t.Fatal(err)
		}
	}
	if got := v.repl.rounds.Load(); got != 2 {
		t.Fatalf("%d callers before and %d during a round took %d rounds, want 2", callers, callers, got)
	}
}

// The leadership ends while a round asks: the node has handed it over, or
// has heard of another leader. Whoever waits for that round is refused when
// it ends, and whoever waits for the next one right after: nobody sits out a
// wait of his own.
func TestConfirmLeadership_ARoundThatEndsWithTheLeadership(t *testing.T) {
	const callers = 8
	v := leadingVoter(t)
	held := holdRounds(v)
	ctx := context.Background()

	answers := make(chan error, 2*callers)
	ask := func(since leadership.Mark) { answers <- v.db.ConfirmLeadership(ctx, since) }
	first := v.db.LeadershipMark()
	for range callers {
		go ask(first)
	}
	held.awaitBegin(t)
	wait.Until(t, wait.DefaultTimeout, "the first callers to wait", func() bool {
		running, _ := v.db.confirmed.waiters()
		return running == callers
	})
	second := v.db.LeadershipMark()
	for range callers {
		go ask(second)
	}
	wait.Until(t, wait.DefaultTimeout, "the later callers to wait for the next round", func() bool {
		running, next := v.db.confirmed.waiters()
		return running == callers && next == callers
	})

	v.repl.leading.Store(false)
	close(held.goOn)
	for range 2 * callers {
		select {
		case err := <-answers:
			if !refusedAsNotLeader(err) {
				t.Fatalf("a caller of a round that ended with the leadership: %v, want the refusal of a node that does not lead", err)
			}
		case <-time.After(wait.DefaultTimeout):
			t.Fatal("a caller still waits, although the leadership has ended")
		}
	}
	// Those of the next round are told by a round that ends as it begins.
	if got := v.repl.rounds.Load(); got > 2 {
		t.Fatalf("the voter asked %d times, want twice at most", got)
	}
	if err := v.db.ConfirmLeadership(ctx, first); !refusedAsNotLeader(err) {
		t.Fatalf("a caller that comes after: %v, want a refusal", err)
	}
	if got := v.repl.rounds.Load(); got > 2 {
		t.Fatalf("the voter asked again, %d times in all, although it follows", got)
	}
}

// A caller whose client has gone stops waiting. The round goes on for the
// others, and a round that nobody waits for any more is not held.
func TestConfirmLeadership_ACallerThatGivesUpLeavesTheRound(t *testing.T) {
	v := leadingVoter(t)
	held := holdRounds(v)
	since := v.db.LeadershipMark()

	stays := make(chan error, 1)
	go func() { stays <- v.db.ConfirmLeadership(context.Background(), since) }()
	held.awaitBegin(t)

	gone, giveUp := context.WithCancel(context.Background())
	left := make(chan error, 2)
	go func() { left <- v.db.ConfirmLeadership(gone, since) }()
	// This one came in while the round was asking, so it is alone in the next.
	go func() { left <- v.db.ConfirmLeadership(gone, v.db.LeadershipMark()) }()
	wait.Until(t, wait.DefaultTimeout, "both to wait", func() bool {
		running, next := v.db.confirmed.waiters()
		return running == 2 && next == 1
	})
	giveUp()
	for range 2 {
		select {
		case err := <-left:
			if !refusedAsNotLeader(err) {
				t.Fatalf("a caller that gave up: %v, want the refusal of a request that was not answered", err)
			}
		case <-time.After(wait.DefaultTimeout):
			t.Fatal("a caller whose context has ended still waits for the round")
		}
	}
	if running, next := v.db.confirmed.waiters(); running != 1 || next != 0 {
		t.Fatalf("%d wait for the round and %d for the next, want the one that stayed", running, next)
	}
	close(held.goOn)
	if err := <-stays; err != nil {
		t.Fatalf("the caller that stayed: %v", err)
	}
	wait.Until(t, wait.DefaultTimeout, "the rounds to end", func() bool {
		v.db.confirmed.mu.Lock()
		defer v.db.confirmed.mu.Unlock()
		return v.db.confirmed.running == nil && v.db.confirmed.next == nil
	})
	if got := v.repl.rounds.Load(); got != 1 {
		t.Fatalf("the voter asked %d times, want once: nobody waited for a second round", got)
	}
}

// A request that passed no gate may still have read the store, so everything
// the node led when the request came in is confirmed. One that passed the gate
// of one group asks that group alone.
func TestRequestConfirmsTheGroupsItWasDecidedFrom(t *testing.T) {
	a, b := leadingVoter(t), leadingVoter(t)
	groups := []leadership.Group{a.db, b.db}
	rounds := func() [2]int64 { return [2]int64{a.repl.rounds.Load(), b.repl.rounds.Load()} }

	ctx, req := leadership.Begin(context.Background(), groups)
	if err := req.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rounds(); got != [2]int64{1, 1} {
		t.Fatalf("a request that named no group asked %v, want both groups once", got)
	}

	ctx, req = leadership.Begin(context.Background(), groups)
	if err := b.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	if err := req.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rounds(); got != [2]int64{1, 2} {
		t.Fatalf("a request that passed the gate of the second group asked %v, want that group alone", got)
	}

	// One that commits in the group it was decided from asks nobody.
	ctx, req = leadership.Begin(context.Background(), groups)
	if err := a.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	a.write(t, "the-request")
	if err := req.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rounds(); got != [2]int64{1, 2} {
		t.Fatalf("a request that committed asked %v, want nobody", got)
	}

	// The second group has lost its leader; the request did not touch it.
	b.repl.deposed.Store(true)
	ctx, req = leadership.Begin(context.Background(), groups)
	if err := a.db.RequireCurrentLeader(ctx); err != nil {
		t.Fatal(err)
	}
	if err := req.Confirm(ctx); err != nil {
		t.Fatalf("a request of the first group, while the second is lost: %v", err)
	}
	// A request that named no group is refused for it.
	ctx, req = leadership.Begin(context.Background(), groups)
	if err := req.Confirm(ctx); !refusedAsNotLeader(err) {
		t.Fatalf("a request that may have read a group that is lost: %v, want a refusal", err)
	}
}

// The gate in front of the dispatch index notes the group as the plain gate
// does: it is the gate of every change of a task.
func TestTheDispatchGateNotesTheGroup(t *testing.T) {
	v := leadingVoter(t)
	if err := v.tasks.EnsureLeaderDispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	other := leadingVoter(t)
	ctx, req := leadership.Begin(context.Background(), []leadership.Group{other.db, v.db})
	if err := v.tasks.EnsureLeaderDispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := req.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := [2]int64{other.repl.rounds.Load(), v.repl.rounds.Load()}; got != [2]int64{0, 1} {
		t.Fatalf("after the dispatch gate of the second group the request asked %v, want that group alone", got)
	}
}

// Many requests at once, each of which either commits or asks: the race
// detector reads along.
func TestConfirmLeadership_CommitsAndCallersTogether(t *testing.T) {
	v := leadingVoter(t)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			for j := range 20 {
				ctx, req := leadership.Begin(context.Background(), []leadership.Group{v.db})
				if err := v.db.RequireCurrentLeader(ctx); err != nil {
					t.Error(err)
					return
				}
				if (i+j)%3 == 0 {
					if err := v.db.Set([]byte("codeq/test/together"), []byte("x")); err != nil {
						t.Error(err)
						return
					}
				}
				if err := req.Confirm(ctx); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if got, most := v.repl.rounds.Load(), int64(32*20); got == 0 || got > most {
		t.Fatalf("%d rounds for %d requests", got, most)
	}
}
