package pebble

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0028: two changes of one task happen one after the other.

const rivalWorker = "worker-rival"

// interleave starts second at the one moment that matters: first has read the
// task and is about to commit. first goes on when second is done, or waits for
// something that first holds. No clock takes part, so the order is the same on
// every run. When first commits nothing there is no such moment, and second
// follows it.
func interleave(db *DB, first, second func() error) (firstErr, secondErr error) {
	defer func() { db.onWrite = nil }()
	return interleaveAt(db, func(window func()) { db.onWrite = window }, first, second)
}

// interleaveAt is interleave with a moment of the caller's choice: at arranges
// for window to run in it.
func interleaveAt(db *DB, at func(window func()), first, second func() error) (firstErr, secondErr error) {
	waits := make(chan struct{}, 1)
	onWait := func() {
		select {
		case waits <- struct{}{}:
		default:
		}
	}
	db.stripes.onWait, db.keyStripes.onWait = onWait, onWait
	defer func() { db.stripes.onWait, db.keyStripes.onWait = nil, nil }()
	done := make(chan error, 1)
	var started atomic.Bool
	at(func() {
		if !started.CompareAndSwap(false, true) {
			return
		}
		go func() { done <- second() }()
		select {
		case err := <-done:
			done <- err
		case <-waits:
		}
	})
	firstErr = first()
	if started.CompareAndSwap(false, true) { // there was no window, and there is none in second
		return firstErr, second()
	}
	return firstErr, <-done
}

// changeFixture is a store on which one task at a time is brought into a state
// and changed.
type changeFixture struct {
	*countFixture
	t       *testing.T
	results *ResultRepository
	runs    int
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	return changeFixtureOn(t, openTestDB(t))
}

func changeFixtureOn(t *testing.T, db *DB) *changeFixture {
	t.Helper()
	counted := countFixtureOn(db)
	counted.reaper.now = counted.repo.clock
	results := NewResultRepository(counted.db, time.UTC)
	results.clock = counted.repo.clock
	return &changeFixture{countFixture: counted, t: t, results: results}
}

// stopTime makes the clock of the fixture stand still, so that only skew moves it.
// The store counts in whole seconds: a delay of one second is over when the next one
// begins, and on a busy machine that is before the test goes on.
func (f *changeFixture) stopTime() {
	now := time.Now()
	f.repo.clock = func() time.Time { return now.Add(f.skew) }
	f.reaper.now, f.results.clock = f.repo.clock, f.repo.clock
}

// serve gives the fixture the store db as a server has it, with hint queues that
// hold hintCap hints.
func (f *changeFixture) serve(db *DB, hintCap int, clock func() time.Time) {
	f.db, f.repo = db, newTaskRepository(db, time.UTC, "fixed", 1, 5, hintCap)
	f.repo.clock, f.repo.reconcile.interval = clock, 0
	f.reaper = NewReaper(db, time.UTC, slog.New(slog.DiscardHandler), ReaperOptions{
		BackoffPolicy: "fixed", BackoffBaseSeconds: 1, BackoffMaxSeconds: 5, OnDelayed: f.repo.NoteDelayed,
		LeaderReady: f.repo.EnsureLeaderDispatch,
	})
	f.results = NewResultRepository(db, time.UTC)
	f.reaper.now, f.results.clock = clock, clock
}

// withoutBackoff makes a task whose lease ran out due again at once, in the
// delayed set.
func (f *changeFixture) withoutBackoff() {
	f.repo.backoffPolicy, f.repo.backoffBaseSeconds, f.repo.backoffMaxSeconds = "exp_equal_jitter", 1, 1
	f.reaper.backoffPolicy, f.reaper.backoffBaseSeconds, f.reaper.backoffMaxSeconds = "exp_equal_jitter", 1, 1
}

// changed names the task of one run.
type changed struct {
	id  string
	cmd domain.Command
}

// change is something the server does to a task.
type change struct {
	name string
	run  func(f *changeFixture, task changed) error
}

func submitChange(status domain.TaskStatus) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		_, err := f.results.Finish(context.Background(), submissionBy(countWorker, countTenant, task.id, status))
		return err
	}
}

func nackChange(delaySeconds int) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		_, err := f.repo.Nack(context.Background(), task.id, countWorker, countTenant, coretask.Nack{DelaySeconds: delaySeconds}, coretask.Limits{MaxAttempts: 3})
		return err
	}
}

func purgeChange(state domain.QueueState) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		_, err := f.repo.PurgeQueue(context.Background(), task.cmd, countTenant, state, 10)
		return err
	}
}

// The changes a worker, the server and a claim make.
var (
	completeIt = change{"result", submitChange(domain.StatusCompleted)}
	failIt     = change{"failed result", submitChange(domain.StatusFailed)}
	stopIt     = change{"cancelled result", submitChange(domain.StatusCancelled)}
	batchIt    = change{"batch of results", func(f *changeFixture, task changed) error {
		out := f.results.FinishMany(context.Background(), []coretask.Submission{
			submissionBy(countWorker, countTenant, "no-such-task", domain.StatusCompleted),
			submissionBy(countWorker, countTenant, task.id, domain.StatusCompleted),
		})
		return out[1].Err
	}}
	nackIt     = change{"nack", nackChange(0)}
	nackLater  = change{"nack with a delay", nackChange(4)}
	progressIt = change{"progress", func(f *changeFixture, task changed) error {
		_, err := f.repo.Progress(context.Background(), task.id, countWorker, countTenant, []byte(`{"step":1}`))
		return err
	}}
	heartbeatIt = change{"heartbeat", func(f *changeFixture, task changed) error {
		_, err := f.repo.Heartbeat(context.Background(), task.id, countWorker, countTenant, 600)
		return err
	}}
	deferIt = change{"defer", func(f *changeFixture, task changed) error {
		_, err := f.repo.Defer(context.Background(), task.id, countWorker, countTenant, coretask.Deferral{}, coretask.Limits{MaxAttempts: 3})
		return err
	}}
	sweepIt = change{"sweep of the reaper", func(f *changeFixture, task changed) error {
		_, _, err := f.reaper.endExpiredLease(context.Background(), task.id, f.reaper.clock().Unix())
		return err
	}}
	repairIt = change{"lease repair of a claim", func(f *changeFixture, task changed) error {
		_, err := f.repo.repairLease(context.Background(), task.id, KeyInprog(task.cmd, countTenant, task.id), coretask.Limits{MaxAttempts: 3})
		return err
	}}
	moveIt = change{"delayed move", func(f *changeFixture, task changed) error {
		_, err := f.repo.moveDueDelayedForTenant(context.Background(), task.cmd, 50, countTenant)
		return err
	}}
	claimIt = change{"claim", func(f *changeFixture, task changed) error {
		_, _, err := f.repo.Claim(context.Background(), rivalWorker, []domain.Command{task.cmd}, 60, 50, 3, countTenant)
		return err
	}}
	claimManyIt = change{"batch claim", func(f *changeFixture, task changed) error {
		_, err := f.repo.ClaimMany(context.Background(), rivalWorker, []domain.Command{task.cmd}, 60, 5, 50, 3, countTenant)
		return err
	}}
)

// The changes a producer, an administrator and retention make.
var (
	cancelIt = change{"cancel", func(f *changeFixture, task changed) error {
		_, err := f.repo.CancelTask(context.Background(), coretask.Cancel{TaskID: task.id, TenantID: countTenant, Command: task.cmd, Reason: cancelReason})
		return err
	}}
	requeueIt = change{"requeue from the dead letters", func(f *changeFixture, task changed) error {
		_, err := f.repo.RequeueDLQTask(context.Background(), task.id)
		return err
	}}
	requeueAll = change{"requeue of the dead letters", func(f *changeFixture, task changed) error {
		_, err := f.repo.RequeueDLQ(context.Background(), task.cmd, countTenant, 10)
		return err
	}}
	deleteIt = change{"delete", func(f *changeFixture, task changed) error {
		return f.repo.DeleteTask(context.Background(), task.id)
	}}
	purgeReady   = change{"purge of the ready tasks", purgeChange(domain.QueueStateReady)}
	purgeDelayed = change{"purge of the delayed tasks", purgeChange(domain.QueueStateDelayed)}
	purgeDead    = change{"purge of the dead letters", purgeChange(domain.QueueStateDLQ)}
	retainIt     = change{"retention sweep", func(f *changeFixture, task changed) error {
		var hits []ttlHit
		for _, key := range f.retention(task.id) {
			hits = append(hits, ttlHit{key: key, id: task.id})
		}
		_, err := dropExpiredBodies(f.db, hits)
		return err
	}}
	cleanIt = change{"cleanup by the tenant", func(f *changeFixture, task changed) error {
		var due []dueEntry
		for _, key := range f.retention(task.id) {
			due = append(due, dueEntry{key: key, id: task.id})
		}
		_, err := f.repo.dropFinished(countTenant, due)
		return err
	}}
	forgetIt = change{"retention of the queue", func(f *changeFixture, task changed) error {
		found, err := f.repo.Get(context.Background(), task.id)
		if err != nil || found.FinishedAt == nil {
			return nil
		}
		_, err = f.db.dropOverdue(f.db.leadershipEpoch(), [][]byte{doneKey(found)})
		return err
	}}
)

// retention returns the retention entries of a task, also while the state of the
// store is being replaced.
func (f *changeFixture) retention(id string) [][]byte {
	lower, upper := PrefixTTL()
	it, err := f.db.Raw().NewIter(&pebbledb.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		panic(err)
	}
	defer it.Close()
	var keys [][]byte
	for valid := it.First(); valid; valid = it.Next() {
		if got, ok := retentionEntryID(it.Key()); ok && got == id {
			keys = append(keys, slices.Clone(it.Key()))
		}
	}
	return keys
}

// put writes the keys of entries that an older release left behind.
func (f *changeFixture) put(t *testing.T, keys ...[]byte) {
	t.Helper()
	for _, key := range keys {
		if err := f.db.Set(key, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// heldExpired brings a new task into the hands of countWorker, with a lease
// that has run out.
func (f *changeFixture) heldExpired(t *testing.T, cmd domain.Command) *domain.Task {
	t.Helper()
	task := f.claimNew(t, cmd)
	f.expireLease(t, task)
	return task
}

// overdue is a delayed entry of the task that is due already.
func (f *changeFixture) overdue(task *domain.Task) []byte {
	return KeyDelayed(task.Command, countTenant, unixSeconds(f.repo.now())-1, task.ID)
}

// taskState is a state a task is changed from, and what can happen to it there.
type taskState struct {
	name    string
	enter   func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task
	changes []change
}

var taskStates = []taskState{
	{
		"its lease has run out",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			return f.heldExpired(t, cmd)
		},
		[]change{completeIt, failIt, batchIt, nackIt, nackLater, deferIt, heartbeatIt, progressIt, sweepIt, repairIt, claimIt, claimManyIt, requeueIt, deleteIt, purgeReady, purgeDelayed, cancelIt, stopIt},
	},
	{
		"its lease has run out and an old delayed entry is due",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.heldExpired(t, cmd)
			f.put(t, f.overdue(task))
			return task
		},
		[]change{completeIt, failIt, nackIt, heartbeatIt, sweepIt, repairIt, moveIt, claimIt, requeueIt, deleteIt, purgeReady, purgeDelayed, cancelIt},
	},
	{
		"its delay is over",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.claimNew(t, cmd)
			f.deferTask(t, task, 5, coretask.Limits{})
			f.skew += 10 * time.Second
			return task
		},
		[]change{moveIt, claimIt, claimManyIt, completeIt, sweepIt, requeueIt, deleteIt, purgeReady, purgeDelayed, cancelIt},
	},
	{
		// Two requeues of one lease, one with a delay, could leave this
		// behind before v0.6.0.
		"its delay is over and an old ready entry is queued",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.claimNew(t, cmd)
			f.deferTask(t, task, 5, coretask.Limits{})
			f.skew += 10 * time.Second
			seq := f.db.NextSeq()
			f.put(t, KeyPending(cmd, countTenant, 0, seq, task.ID))
			f.repo.publishPending(cmd, countTenant, 0, seq, task.ID)
			return task
		},
		[]change{moveIt, claimIt, claimManyIt, deleteIt, purgeReady, purgeDelayed, cancelIt},
	},
	{
		"it is ready and an old in-progress entry is left",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.claimNew(t, cmd)
			f.deferTask(t, task, 0, coretask.Limits{})
			f.put(t, KeyInprog(cmd, countTenant, task.ID))
			return task
		},
		[]change{repairIt, claimIt, claimManyIt, requeueIt, deleteIt, purgeReady, cancelIt},
	},
	{
		"it is dead-lettered",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.claimNew(t, cmd)
			finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
			return task
		},
		[]change{requeueIt, requeueAll, deleteIt, purgeDead, purgeReady, retainIt, cleanIt, forgetIt, completeIt, sweepIt, claimIt, cancelIt},
	},
	{
		// Whatever comes first ends it, and nothing brings it back.
		"a cancel was requested and its lease has run out",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.heldAndCancelled(t, cmd)
			f.expireLease(t, task)
			return task
		},
		[]change{stopIt, completeIt, failIt, batchIt, nackIt, nackLater, deferIt, heartbeatIt, progressIt, sweepIt, repairIt, claimIt, claimManyIt, requeueIt, deleteIt, cancelIt},
	},
	{
		"it is cancelled",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := f.enqueue(t, cmd, 5)
			f.cancel(t, task, cancelReason)
			return task
		},
		[]change{cancelIt, deleteIt, retainIt, cleanIt, forgetIt, completeIt, requeueIt, sweepIt, claimIt},
	},
}

// givesWay holds the changes that find nothing to do while another one has the
// task, and what is left of them then. A claim still repairs leases and moves
// the tasks that are due; it takes this one next time. A purge reports that
// there is more to purge.
var givesWay = map[string]func(*changeFixture, changed) error{
	claimIt.name:      claimNothing,
	claimManyIt.name:  claimNothing,
	moveIt.name:       doNothing,
	purgeReady.name:   doNothing,
	purgeDelayed.name: doNothing,
	purgeDead.name:    doNothing,
	// Of two attempts to deliver the same callback one counts.
	deliverIt.name:  doNothing,
	postponeIt.name: doNothing,
	giveUpIt.name:   doNothing,
}

func doNothing(*changeFixture, changed) error { return nil }

func claimNothing(f *changeFixture, task changed) error {
	ctx := context.Background()
	_, moveErr := f.repo.moveDueDelayedForTenant(ctx, task.cmd, 50, countTenant)
	_, repairErr := f.repo.requeueExpired(ctx, task.cmd, 50, 3, countTenant)
	return errors.Join(moveErr, repairErr)
}

// outcome is what two changes of a task came to. It leaves out what depends on
// the moment: times, sequences and scores.
type outcome struct {
	first, second string // error codes
	task          string
}

func codeOf(err error) string {
	if err == nil {
		return "ok"
	}
	return domain.CodeOf(err)
}

// entries lists the kinds of queue entry the task has.
func (f *changeFixture) entries(t *testing.T, task changed) []string {
	t.Helper()
	lower := []byte(pQueue + cmdSeg(task.cmd) + "/")
	it, err := f.db.Iter(lower, prefixUpper(lower))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	var kinds []string
	for valid := it.First(); valid; valid = it.Next() {
		if indexedID(it.Key()) == task.id {
			kinds = append(kinds, strings.Split(string(it.Key()[len(lower):]), "/")[1])
		}
	}
	slices.Sort(kinds)
	return kinds
}

// describe tells the state of a task and what the store and the lease table
// keep about it, whether a task that waits can be claimed, and what the outbox
// holds, which is empty then.
func (f *changeFixture) describe(t *testing.T, task changed) string {
	t.Helper()
	return fmt.Sprintf("%s, callbacks %q", f.describeTask(t, task), takeCallbacks(t, f.db))
}

func (f *changeFixture) describeTask(t *testing.T, task changed) string {
	t.Helper()
	_, leased := f.db.Leases.Get(task.id)
	routed, err := f.repo.QueueStats(context.Background(), deadLettersOf(task.cmd), countTenant)
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.repo.Get(context.Background(), task.id)
	if err != nil {
		// An entry of a task that is gone goes with the claim that meets it.
		if ghost := f.claim(t, task.cmd); ghost != nil {
			t.Fatalf("a claim returned the deleted task: %+v", ghost)
		}
		return fmt.Sprintf("%s, entries %v, leased %v, copies %d", codeOf(err), f.entries(t, task), leased, routed.Ready)
	}
	kinds := f.entries(t, task)
	state := fmt.Sprintf("%s at %s, worker %q, lease ends %v, claimed %v, finished %v, attempts %d, deferrals %d, error %q, cancel requested %v, progress %s, result %v, entries %v, leased %v, log %v, copies %d",
		got.Status, got.LastKnownLocation, got.WorkerID, got.LeaseUntil != "", got.ClaimedAt != nil, got.FinishedAt != nil, got.Attempts, got.Deferrals, got.Error, coretask.CancelRequested(got), got.Progress, stored(t, f.db, KeyResult(task.id)), kinds, leased, ends(got.AttemptLog), routed.Ready)
	if got.Status == domain.StatusPending {
		f.skew += time.Hour // whatever it waits for is over
		if again := f.claim(t, task.cmd); again == nil || again.ID != task.id {
			return state + ", and no claim finds it"
		}
	}
	return state
}

// TestTwoChangesOfATaskEndLikeOneAfterTheOther puts every change of a task into
// the window between the read and the commit of every other one, from every
// state in which both are possible. Task, index entries, lease and answers must
// come out as if one had run after the other, in either order. It does so while
// the store keeps the finished index and the attempt logs, and while it does not
// yet, and also where every queue has a dead-letter topic and every task a
// webhook. The end of a task has one callback then, whoever brings it about.
func TestTwoChangesOfATaskEndLikeOneAfterTheOther(t *testing.T) {
	t.Parallel()
	t.Run("as v0.6.0 stores tasks", func(t *testing.T) { testTwoChangesOfATask(t, newChangeFixture(t), taskStates) })
	t.Run("with the finished index", func(t *testing.T) {
		f := newFinishFixture(t)
		testTwoChangesOfATask(t, f, taskStates)
		checkFinishedIndex(t, f.db)
	})
	// A store for each state, because whoever looks for the callbacks of a task reads
	// past the ones of all tasks before it.
	for _, state := range append(callbackStates, taskStates...) {
		t.Run("with dead-letter topics and callbacks, "+state.name, func(t *testing.T) {
			f := newFinishFixture(t)
			enforcePolicies(f.db)
			f.db.SetTopicPolicyReader(expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
				topic := queuetopic.Topic{TenantID: tenant, TopicName: name}
				if !strings.HasSuffix(name, string(deadLettersOf(""))) {
					topic.Policy.DeadLetterTopicRef = string(deadLettersOf(domain.Command(name)))
				}
				return topic, nil
			}))
			f.webhook = endingHook
			f.db.SetCallbackOutbox(func() bool { return true })
			testTwoChangesOfATask(t, f, []taskState{state})
			checkFinishedIndex(t, f.db)
		})
	}
}

// deadLettersOf is the queue that gets the dead letters of cmd.
func deadLettersOf(cmd domain.Command) domain.Command { return cmd + "-dlq" }

func testTwoChangesOfATask(t *testing.T, f *changeFixture, states []taskState) {
	t.Helper()
	t.Parallel()
	f.stopTime()
	for _, from := range states {
		t.Run(from.name, func(t *testing.T) {
			// run brings a new task into the state and changes it twice.
			run := func(first, second change, how func(db *DB, first, second func() error) (error, error)) outcome {
				f.runs++
				cmd := domain.Command(fmt.Sprintf("change-%d", f.runs))
				task := changed{id: from.enter(t, f, cmd).ID, cmd: cmd}
				firstErr, secondErr := how(f.db, func() error { return first.run(f, task) }, func() error { return second.run(f, task) })
				return outcome{codeOf(firstErr), codeOf(secondErr), f.describe(t, task)}
			}
			inOrder := func(_ *DB, first, second func() error) (error, error) { return first(), second() }
			reversed := func(_ *DB, first, second func() error) (error, error) {
				secondErr := second()
				return first(), secondErr
			}
			for _, first := range from.changes {
				for _, second := range from.changes {
					allowed := []outcome{run(first, second, inOrder), run(first, second, reversed)}
					if rest, ok := givesWay[first.name]; ok {
						allowed = append(allowed, run(change{first.name, rest}, second, inOrder))
					}
					if rest, ok := givesWay[second.name]; ok {
						allowed = append(allowed, run(first, change{second.name, rest}, inOrder), run(first, change{second.name, rest}, reversed))
					}
					if got := run(first, second, interleave); !slices.Contains(allowed, got) {
						t.Errorf("%q in the window of %q:\n  got %+v\n want one of %+v", second.name, first.name, got, allowed)
					}
				}
			}
		})
	}
}

// TestResultAndRequeueOfItsLease is the first interleaving of #818. A worker
// submits its result as its lease runs out. Whichever comes first counts: the
// result, and then the requeue leaves the task alone, or the requeue, and then
// the result is refused. It used to be acknowledged and undone.
func TestResultAndRequeueOfItsLease(t *testing.T) {
	for _, requeue := range []change{sweepIt, repairIt} {
		for submit, status := range map[*change]domain.TaskStatus{&completeIt: domain.StatusCompleted, &failIt: domain.StatusFailed, &batchIt: domain.StatusCompleted} {
			t.Run(submit.name+" and "+requeue.name, func(t *testing.T) {
				f := newChangeFixture(t)
				const cmd = domain.Command("result-or-requeue")
				run := func(first, second change) (*domain.Task, error, error) {
					t.Helper()
					task := changed{id: f.heldExpired(t, cmd).ID, cmd: cmd}
					firstErr, secondErr := interleave(f.db, func() error { return first.run(f, task) }, func() error { return second.run(f, task) })
					return f.stored(t, task.id), firstErr, secondErr
				}

				kept, submitErr, requeueErr := run(*submit, requeue)
				if submitErr != nil || requeueErr != nil {
					t.Fatalf("result first: %v, then the requeue: %v; want the result accepted although its lease has run out", submitErr, requeueErr)
				}
				if kept.Status != status || kept.Attempts != 1 || !stored(t, f.db, KeyResult(kept.ID)) {
					t.Fatalf("an acknowledged result was undone: the task is %+v", kept)
				}

				taken, requeueErr, submitErr := run(requeue, *submit)
				if requeueErr != nil || !errors.Is(submitErr, domain.ErrTaskNotInProgress) {
					t.Fatalf("requeue first: %v, then the result: %v; want ErrTaskNotInProgress", requeueErr, submitErr)
				}
				if taken.Status != domain.StatusPending || taken.ResultKey != "" || stored(t, f.db, KeyResult(taken.ID)) {
					t.Fatalf("a refused result left a trace: the task is %+v", taken)
				}
				f.skew += time.Hour // the retry is due
				if again := f.claim(t, cmd); again == nil || again.ID != taken.ID || again.Attempts != 2 {
					t.Fatalf("claim after the requeue: %+v; want the second delivery of %s", again, taken.ID)
				}
			})
		}
	}
}

// TestDelayedMoveKeepsTheEntryOfALaterRequeue is the second interleaving of
// #818. The move meets a delayed entry whose task does not wait any more and
// drops it. A requeue in the same second writes the very same entry again, and
// the move used to drop that one: the task stayed PENDING in no queue.
func TestDelayedMoveKeepsTheEntryOfALaterRequeue(t *testing.T) {
	f := newChangeFixture(t)
	f.withoutBackoff()
	second := time.Now().Truncate(time.Second)
	f.repo.clock = func() time.Time { return second }
	f.reaper.now = f.repo.clock
	const cmd = domain.Command("same-second")
	held := f.heldExpired(t, cmd)
	entry := KeyDelayed(cmd, countTenant, unixSeconds(second), held.ID)
	f.put(t, entry)

	task := changed{id: held.ID, cmd: cmd}
	moveErr, requeueErr := interleave(f.db, func() error { return moveIt.run(f, task) }, func() error { return sweepIt.run(f, task) })
	if moveErr != nil || requeueErr != nil {
		t.Fatalf("move: %v, requeue: %v", moveErr, requeueErr)
	}
	got := f.stored(t, task.id)
	if got.Status != domain.StatusPending || got.LastKnownLocation != domain.LocationDelayed || !stored(t, f.db, entry) {
		t.Fatalf("after the move and the requeue the task is %+v, delayed entry kept: %v", got, stored(t, f.db, entry))
	}
	if again := f.claim(t, cmd); again == nil || again.ID != task.id || again.Attempts != 2 {
		t.Fatalf("claim after the requeue: %+v; want the second delivery of %s", again, task.id)
	}
}

// applyingReplicator commits every write to the local store, as a Raft leader
// does, and runs applied before the writer hears of it.
type applyingReplicator struct {
	*ambiguousAbsoluteReplicator
	applied func()
}

func (r *applyingReplicator) Replicate(repr []byte) error {
	err := r.ambiguousAbsoluteReplicator.Replicate(repr)
	if r.applied != nil {
		r.applied()
	}
	return err
}

// TestClaimKeepsTheLeaseItTook: a queue too deep for its hints is refilled from
// the store, so a claim can find a task before the nack that returned it has
// dropped the old lease. It must not drop the lease of the claim, or nobody
// would take the task back from a worker that dies.
func TestClaimKeepsTheLeaseItTook(t *testing.T) {
	ctx := context.Background()
	const cmd = domain.Command("deep-queue")
	db := openTestDB(t)
	replicator := &applyingReplicator{ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()}}
	db.AttachReplicator(replicator)
	repo := newTaskRepository(db, time.UTC, "fixed", 1, 5, 1) // one hint per queue
	repo.reconcile.interval = time.Hour
	enqueue := func() string {
		t.Helper()
		task, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 5, "", "", "", time.Time{}, countTenant)
		if err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	claim := func(worker string) (*domain.Task, error) {
		task, _, err := repo.Claim(ctx, worker, []domain.Command{cmd}, 60, 50, 3, countTenant)
		return task, err
	}
	nacked := enqueue()
	if task, err := claim(countWorker); err != nil || task == nil || task.ID != nacked {
		t.Fatalf("claim: %+v, %v", task, err)
	}
	for range 3 {
		enqueue()
	}
	nackErr, claimErr := interleaveAt(db, func(window func()) { replicator.applied = window }, func() error {
		_, err := repo.Nack(ctx, nacked, countWorker, countTenant, coretask.Nack{}, coretask.Limits{})
		return err
	}, func() error {
		for {
			if task, err := claim(rivalWorker); err != nil || task == nil || task.ID == nacked {
				return err
			}
		}
	})
	replicator.applied = nil
	if nackErr != nil || claimErr != nil {
		t.Fatalf("nack: %v, claim: %v", nackErr, claimErr)
	}
	if got := mustGet(t, repo, nacked); got.Status != domain.StatusInProgress || got.WorkerID != rivalWorker {
		t.Fatalf("after the claim the task is %+v", got)
	}
	if lease, held := db.Leases.Get(nacked); !held || lease.workerID != rivalWorker {
		t.Fatalf("the lease of the claim is %+v, held: %v", lease, held)
	}
}

// TestSweepFollowsTheLeaseOfTheTask: the lease table only says where to look.
// A lease that it shows as ended runs on when the task says so.
func TestSweepFollowsTheLeaseOfTheTask(t *testing.T) {
	f := newChangeFixture(t)
	task := f.claimNew(t, "table-behind")
	want, _ := f.db.Leases.Get(task.ID)
	f.db.Leases.Set(task.ID, task.WorkerID, task.Command, task.TenantID, 1)
	if moved, err := f.reaper.sweepLeases(context.Background()); err != nil || moved != 0 {
		t.Fatalf("sweep moved %d, %v; want the task left alone", moved, err)
	}
	if got := f.stored(t, task.ID); got.Status != domain.StatusInProgress || got.WorkerID != countWorker {
		t.Fatalf("after the sweep the task is %+v", got)
	}
	if lease, held := f.db.Leases.Get(task.ID); !held || lease != want {
		t.Fatalf("the lease table has %+v, held: %v; want %+v", lease, held, want)
	}
}

// TestRetentionLeavesARequeuedTaskAlone: retention finds its tasks in a scan and
// removes them later. One that was requeued and claimed in between keeps its
// body and its lease.
func TestRetentionLeavesARequeuedTaskAlone(t *testing.T) {
	ctx := context.Background()
	for _, sweep := range []change{retainIt, cleanIt} {
		f := newChangeFixture(t)
		const cmd = domain.Command("requeued-in-time")
		ended := f.claimNew(t, cmd)
		finishAs(t, f.results, countWorker, countTenant, ended.ID, domain.StatusFailed)
		due := changed{id: ended.ID, cmd: cmd} // the scan has found it
		if _, err := f.repo.RequeueDLQTask(ctx, ended.ID); err != nil {
			t.Fatalf("requeue: %v", err)
		}
		if again := f.claim(t, cmd); again == nil || again.ID != ended.ID {
			t.Fatalf("claim after the requeue: %+v", again)
		}
		if err := sweep.run(f, due); err != nil {
			t.Fatalf("%s: %v", sweep.name, err)
		}
		if got := f.stored(t, ended.ID); got.Status != domain.StatusInProgress || got.WorkerID != countWorker {
			t.Fatalf("after the %s the task is %+v", sweep.name, got)
		}
		if _, held := f.db.Leases.Get(ended.ID); !held {
			t.Fatalf("the %s dropped the lease of a task it left alone", sweep.name)
		}
	}
}

// TestStripesOfSeveralTasksAreTakenInOneOrder: two batches with tasks in
// common, named in opposite orders, never wait for each other.
func TestStripesOfSeveralTasksAreTakenInOneOrder(t *testing.T) {
	db := openTestDB(t)
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = fmt.Sprintf("task-%d", i)
	}
	ids = append(ids, ids[0]) // a task named twice
	backwards := slices.Clone(ids)
	slices.Reverse(backwards)
	finished := make(chan struct{})
	var batches sync.WaitGroup
	for _, batch := range [][]string{ids, backwards, ids, backwards} {
		batches.Go(func() {
			for range 500 {
				db.lockTasks(batch).Unlock()
			}
		})
	}
	go func() { batches.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("two batches wait for each other")
	}
	for i := range db.stripes.mu {
		if !db.stripes.mu[i].TryLock() {
			t.Fatalf("stripe %d is still held", i)
		}
		db.stripes.mu[i].Unlock()
	}
}

// TestAcknowledgedResultsAreFinal lets everything happen at once: results that
// come late, the reaper, and claims that repair leases, move delayed tasks and
// submit results of their own. Every task ends with exactly one acknowledged
// result, and it is the one that is stored.
func TestAcknowledgedResultsAreFinal(t *testing.T) {
	ctx := context.Background()
	const cmd, tasks = domain.Command("all-at-once"), 200
	f := newChangeFixture(t)
	f.withoutBackoff()
	ids := make([]string, tasks)
	for i := range ids {
		ids[i] = f.claimNew(t, cmd).ID
	}
	for _, id := range ids {
		expireLeaseOf(t, f.db, id)
	}
	var mu sync.Mutex
	acknowledged := map[string][]string{} // workers by task
	submit := func(worker, id string) {
		if _, err := f.results.Finish(ctx, submissionBy(worker, countTenant, id, domain.StatusCompleted)); err == nil {
			mu.Lock()
			acknowledged[id] = append(acknowledged[id], worker)
			mu.Unlock()
		}
	}
	completed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(acknowledged) == tasks
	}
	var work sync.WaitGroup
	work.Go(func() {
		for _, id := range ids {
			submit(countWorker, id)
		}
	})
	work.Go(func() {
		for !completed() {
			if _, err := f.reaper.sweepLeases(ctx); err != nil {
				t.Errorf("sweep: %v", err)
				return
			}
		}
	})
	for i := range 4 {
		worker := fmt.Sprintf("rival-%d", i)
		work.Go(func() {
			for !completed() {
				task, ok, err := f.repo.Claim(ctx, worker, []domain.Command{cmd}, 60, 50, 1000, countTenant)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if ok {
					submit(worker, task.ID)
				}
			}
		})
	}
	stopped := make(chan struct{})
	go func() { work.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(6 * wait.DefaultTimeout):
		t.Fatalf("%d of %d tasks were completed", len(acknowledged), tasks)
	}
	for _, id := range ids {
		got := f.stored(t, id)
		if len(acknowledged[id]) != 1 || got.Status != domain.StatusCompleted || !stored(t, f.db, KeyResult(id)) || len(indexKeys(t, f.db, id)) != 0 {
			t.Fatalf("task %s was acknowledged to %q and is %+v with entries %q", id, acknowledged[id], got, indexKeys(t, f.db, id))
		}
	}
}
