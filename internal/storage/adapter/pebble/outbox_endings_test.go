package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the store to ADR 0026: whatever ends a task with a
// webhook stores the callback for it, in the commit that ends the task.

const (
	endingCmd  = domain.Command("ending")
	endingHook = "https://user:pw@receiver.example/hook?token=s3cret"
	// endingNote is in the metadata of the tasks.
	endingNote = "order 4711 of a customer"
)

// endingFixture is a store in which tasks end that somebody wants to hear of.
type endingFixture struct {
	*changeFixture
	outbox *Outbox
	// key is the concurrency key of the tasks that the fixture creates.
	key string
	// asked counts how often the store has asked whether there is an outbox, and
	// callers holds who was on the way to that question.
	asked   int
	callers map[string]bool
	noted   []callback.LaneDue
	// reported are the ends that the store leaves to somebody else.
	reported []domain.ResultRecord
}

func newEndingFixture(t *testing.T, outbox bool) *endingFixture {
	t.Helper()
	// A task with an absolute deadline needs a store that syncs. This one syncs to the
	// memory, because the tests of the endings open hundreds.
	db, err := Open(Options{Path: "store", FS: vfs.NewMem(), FsyncOnCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	prepareAbsolute(db)
	f := &endingFixture{changeFixture: changeFixtureOn(t, db), outbox: NewOutbox(db), callers: map[string]bool{}}
	f.webhook = endingHook
	db.expiryNow = f.repo.clock
	db.SetTopicPolicyReader(expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
		if tenant != countTenant || name != absoluteTestTopic {
			return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: tenant + "." + name}
		}
		return queuetopic.Topic{TenantID: tenant, TopicName: name, UpdatedAt: time.Now(), Policy: queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 7200}}, nil
	}))
	keepFinished(db)
	enforcePolicies(db)
	db.SetCallbackOutbox(func() bool {
		f.asked++
		f.noteCallers()
		return outbox
	})
	f.outbox.OnOwed(func(lane callback.Lane, dueAt time.Time) {
		f.noted = append(f.noted, callback.LaneDue{Lane: lane, DueAt: dueAt})
	})
	report := func(_ context.Context, _ domain.Task, rec domain.ResultRecord) { f.reported = append(f.reported, rec) }
	f.repo.SetDeadLetterCallback(report)
	f.reaper.dlqCallback = report
	return f
}

// noteCallers records the functions of this package that are running now.
func (f *endingFixture) noteCallers() {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for more := true; more; {
		var frame runtime.Frame
		frame, more = frames.Next()
		if _, name, ours := strings.Cut(frame.Function, "/adapter/pebble."); ours {
			name, _, _ = strings.Cut(name, ".func")
			f.callers[name] = true
		}
	}
}

// create makes a task with the webhook and the key of the fixture. Those of the
// topic absoluteTestTopic have an hour until their deadline.
func (f *endingFixture) create(t *testing.T, cmd domain.Command, delay time.Duration, maxAttempts int) *domain.Task {
	t.Helper()
	ctx, visible := domain.WithConcurrency(context.Background(), f.key, 0), time.Time{}
	ctx = domain.WithTaskMetadata(ctx, map[string]string{"note": endingNote})
	if cmd == absoluteTestTopic {
		ctx = domain.WithTaskExpiry(ctx, f.repo.clock().Add(time.Hour))
	}
	if delay > 0 {
		visible = f.repo.clock().Add(delay)
	}
	task, err := f.repo.Enqueue(ctx, cmd, `{"note":"for the worker only"}`, 0, f.webhook, maxAttempts, "", "", "", visible, countTenant)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// The states from which a task ends.
type endingState func(t *testing.T, f *endingFixture) *domain.Task

// unclaimed is a task that nobody holds.
func unclaimed(cmd domain.Command, delay time.Duration) endingState {
	return func(t *testing.T, f *endingFixture) *domain.Task {
		t.Helper()
		return f.create(t, cmd, delay, 3)
	}
}

// inHand is a task in its last delivery.
func inHand(cmd domain.Command) endingState {
	return func(t *testing.T, f *endingFixture) *domain.Task {
		t.Helper()
		f.create(t, cmd, 0, 1)
		return f.claim(t, cmd)
	}
}

// inLine is a task that waits until another one gives up their concurrency key.
// Nobody asked to hear of the other one.
func inLine(cmd domain.Command) endingState {
	return func(t *testing.T, f *endingFixture) *domain.Task {
		t.Helper()
		webhook := f.webhook
		f.key, f.webhook = "customer-42", ""
		inHand(cmd)(t, f)
		f.webhook = webhook
		task := f.create(t, cmd, 0, 3)
		if early := f.claim(t, cmd); early != nil {
			t.Fatalf("%s is claimed while its concurrency key is taken", early.ID)
		}
		requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 1, Parked: 1})
		return task
	}
}

// deferredOnce is a task in its last delivery that has no deferral left.
func deferredOnce(t *testing.T, f *endingFixture) *domain.Task {
	t.Helper()
	f.deferTask(t, inHand(endingCmd)(t, f), 0, oneOfEach)
	return f.claim(t, endingCmd)
}

// withdrawn is state after somebody has asked to cancel the task.
func withdrawn(state endingState) endingState {
	return func(t *testing.T, f *endingFixture) *domain.Task {
		t.Helper()
		task := state(t, f)
		f.cancel(t, task, cancelReason)
		return f.stored(t, task.ID)
	}
}

// later is what happens to a task after its lease has run out.
func later(run func(*changeFixture, changed) error) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		f.expireNow(task.id)
		return run(f, task)
	}
}

// pastDeadline is what happens to a task after its deadline.
func pastDeadline(run func(*changeFixture, changed) error) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		f.skew += 2 * time.Hour
		return run(f, task)
	}
}

var oneOfEach = coretask.Limits{MaxAttempts: 1, MaxDeferrals: 1}

func nackAs(nack coretask.Nack) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		_, err := f.repo.Nack(context.Background(), task.id, countWorker, countTenant, nack, oneOfEach)
		return err
	}
}

func giveBack(f *changeFixture, task changed) error {
	_, err := f.repo.Defer(context.Background(), task.id, countWorker, countTenant, coretask.Deferral{Reason: "shutting down", Abandoned: true}, oneOfEach)
	return err
}

func releaseClaim(f *changeFixture, task changed) error {
	claimed, err := f.repo.Get(context.Background(), task.id)
	if err == nil {
		_, err = f.repo.Release(context.Background(), claimed, oneOfEach)
	}
	return err
}

func sweepDeadlines(f *changeFixture, _ changed) error {
	_, err := f.db.sweepAbsolute(context.Background(), 10)
	return err
}

func sweepLeases(f *changeFixture, _ changed) error {
	_, err := f.reaper.sweepLeases(context.Background())
	return err
}

// The sweeps as the timers of the reaper run them.
func leaseTick(f *changeFixture, _ changed) error {
	_, err := f.reaper.leaseSweep(context.Background())
	return err
}

func retentionTick(f *changeFixture, _ changed) error {
	_, err := f.reaper.ttlSweep(context.Background())
	return err
}

func cleanUp(f *changeFixture, _ changed) error {
	_, err := f.repo.CleanupExpired(context.Background(), 10, f.repo.clock())
	return err
}

// tenantCleanUp removes the tasks of the tenant that will be over in a month.
func tenantCleanUp(f *changeFixture, _ changed) error {
	_, err := f.repo.CleanupFinished(context.Background(), countTenant, 10, f.repo.clock().Add(30*24*time.Hour))
	return err
}

// endings are all the ways a task goes, and the event of each. Whoever adds a way
// adds it here; TestEveryEndingHasItsEvent looks for those that are missing.
var endings = []struct {
	name string
	from endingState
	end  func(*changeFixture, changed) error
	want callback.Type // empty for a way of which the producer does not hear
	// failure is the error of the event.
	failure string
	result  bool
}{
	{"result", inHand(endingCmd), completeIt.run, callback.TaskCompleted, "", true},
	{"batch of results", inHand(endingCmd), batchIt.run, callback.TaskCompleted, "", true},
	{"result before the deadline", inHand(absoluteTestTopic), completeIt.run, callback.TaskCompleted, "", true},
	{"batch of results before the deadline", inHand(absoluteTestTopic), batchIt.run, callback.TaskCompleted, "", true},

	{"failed result", inHand(endingCmd), failIt.run, callback.TaskFailed, failureText, false},
	{"failed result before the deadline", inHand(absoluteTestTopic), failIt.run, callback.TaskFailed, failureText, false},
	{"nack that wants no retry", inHand(endingCmd), nackAs(coretask.Nack{NotRetryable: true, Reason: "no such account"}), callback.TaskFailed, "no such account", false},
	{"nack that wants no retry and says nothing", inHand(endingCmd), nackAs(coretask.Nack{NotRetryable: true}), callback.TaskFailed, coretask.ReasonNotRetryable, false},

	{"nack of the last delivery", inHand(endingCmd), nackAs(coretask.Nack{Reason: "boom"}), callback.TaskDeadLettered, "boom", false},
	{"nack of the last delivery that says nothing", inHand(endingCmd), nackAs(coretask.Nack{}), callback.TaskDeadLettered, coretask.ReasonMaxAttempts, false},
	{"nack of the last delivery before the deadline", inHand(absoluteTestTopic), nackAs(coretask.Nack{}), callback.TaskDeadLettered, coretask.ReasonMaxAttempts, false},
	{"deferral when none is left", deferredOnce, giveBack, callback.TaskDeadLettered, coretask.ReasonMaxDeferrals, false},
	{"claim that did not arrive when no deferral is left", deferredOnce, releaseClaim, callback.TaskDeadLettered, coretask.ReasonMaxDeferrals, false},
	{"lease found by the reaper", inHand(endingCmd), later(sweepLeases), callback.TaskDeadLettered, coretask.ReasonLeaseExpired, false},
	{"lease found by a claim", inHand(endingCmd), later(claimIt.run), callback.TaskDeadLettered, coretask.ReasonLeaseExpired, false},
	{"lease found by a batch claim", inHand(endingCmd), later(claimManyIt.run), callback.TaskDeadLettered, coretask.ReasonLeaseExpired, false},

	{"cancel while it is ready", unclaimed(endingCmd, 0), cancelIt.run, callback.TaskCancelled, cancelReason, false},
	{"cancel while it is delayed", unclaimed(endingCmd, time.Hour), cancelIt.run, callback.TaskCancelled, cancelReason, false},
	{"cancel while it waits for its concurrency key", inLine(endingCmd), cancelIt.run, callback.TaskCancelled, cancelReason, false},
	{"cancel before the deadline", unclaimed(absoluteTestTopic, 0), cancelIt.run, callback.TaskCancelled, cancelReason, false},
	{"result of a cancelled task", withdrawn(inHand(endingCmd)), submitNothing, callback.TaskCancelled, cancelReason, false},
	{"result of a cancelled task before the deadline", withdrawn(inHand(absoluteTestTopic)), submitNothing, callback.TaskCancelled, cancelReason, false},
	{"nack of a cancelled task", withdrawn(inHand(endingCmd)), nackAs(coretask.Nack{Reason: "boom"}), callback.TaskCancelled, cancelReason, false},
	{"nack of a cancelled task before the deadline", withdrawn(inHand(absoluteTestTopic)), nackAs(coretask.Nack{Reason: "boom"}), callback.TaskCancelled, cancelReason, false},
	{"deferral of a cancelled task", withdrawn(inHand(endingCmd)), giveBack, callback.TaskCancelled, cancelReason, false},
	{"claim of a cancelled task that did not arrive", withdrawn(inHand(endingCmd)), releaseClaim, callback.TaskCancelled, cancelReason, false},
	{"lease of a cancelled task found by the reaper", withdrawn(inHand(endingCmd)), later(leaseTick), callback.TaskCancelled, cancelReason, false},
	{"lease of a cancelled task found by a claim", withdrawn(inHand(endingCmd)), later(claimIt.run), callback.TaskCancelled, cancelReason, false},

	{"deadline found by a claim", unclaimed(absoluteTestTopic, 0), pastDeadline(claimIt.run), callback.TaskExpired, "", false},
	{"deadline found by a batch claim", unclaimed(absoluteTestTopic, 0), pastDeadline(claimManyIt.run), callback.TaskExpired, "", false},
	{"deadline found by the delayed move", unclaimed(absoluteTestTopic, time.Minute), pastDeadline(moveIt.run), callback.TaskExpired, "", false},
	{"deadline found by the sweep of the deadlines", unclaimed(absoluteTestTopic, time.Minute), pastDeadline(sweepDeadlines), callback.TaskExpired, "", false},
	{"deadline of one that waits for its concurrency key", inLine(absoluteTestTopic), pastDeadline(sweepDeadlines), callback.TaskExpired, "", false},
	{"deadline found by the sweep of the leases", inHand(absoluteTestTopic), pastDeadline(sweepLeases), callback.TaskExpired, "", false},
	{"deadline found by the sweep of the retention", inHand(absoluteTestTopic), pastDeadline(retainIt.run), callback.TaskExpired, "", false},
	{"deadline found by the reaper", inHand(absoluteTestTopic), pastDeadline(retentionTick), callback.TaskExpired, "", false},
	{"deadline found by a cleanup", inHand(absoluteTestTopic), pastDeadline(cleanUp), callback.TaskExpired, "", false},
	{"deadline of a cancelled task", withdrawn(inHand(absoluteTestTopic)), pastDeadline(sweepLeases), callback.TaskExpired, "", false},

	// Whoever deletes a task or empties a queue means that there is nothing to
	// tell any more (ADR 0019).
	{"delete", unclaimed(endingCmd, 0), deleteIt.run, "", "", false},
	{"purge of the ready tasks", unclaimed(endingCmd, 0), purgeReady.run, "", "", false},
	{"purge of the delayed tasks", unclaimed(endingCmd, time.Hour), purgeDelayed.run, "", "", false},
}

// submitNothing is the answer of a worker that has heard of the cancel.
func submitNothing(f *changeFixture, task changed) error {
	s := submissionBy(countWorker, countTenant, task.id, domain.StatusCancelled)
	s.Result.Result = nil
	_, err := f.results.Finish(context.Background(), s)
	return err
}

// readPending returns the callbacks that are pending, whenever they are due.
func readPending(outbox *Outbox) (all []callback.Owed, err error) {
	lanes, _, err := outbox.Lanes(callback.Lane{}, 100)
	for _, lane := range lanes {
		owed, _, dueErr := outbox.Due(lane.Lane, time.Time{}, time.Now().Add(1000*time.Hour), 100, func(string) bool { return false })
		all, err = append(all, owed...), errors.Join(err, dueErr)
	}
	return all, err
}

func pendingOf(t *testing.T, outbox *Outbox) []callback.Owed {
	t.Helper()
	all, err := readPending(outbox)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// takeCallbacks tells what the outbox holds and empties it.
func takeCallbacks(t *testing.T, db *DB) (held []string) {
	t.Helper()
	lower := []byte(namespace + "outbox/")
	it, err := db.Iter(lower, prefixUpper(lower))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		var d callback.Delivery // the body names the type as well
		if err := json.Unmarshal(it.Value(), &d); err != nil {
			t.Fatal(err)
		}
		kind, _, _ := strings.Cut(string(it.Key()[len(lower):]), "/")
		held = append(held, fmt.Sprintf("%s: %s after %d attempts", kind, d.Type, d.Attempts))
		if err := db.Raw().Delete(it.Key(), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(held) // the store sorts them by the hash in their IDs
	return held
}

// settleChange is the end of an attempt to deliver the callback of a task. The
// courier read it before the attempt, and has kept nothing locked since.
func settleChange(settle func(o *Outbox, d, tried callback.Delivery) error) func(*changeFixture, changed) error {
	return func(f *changeFixture, task changed) error {
		outbox := NewOutbox(f.db)
		owed, err := readPending(outbox)
		for _, o := range owed {
			if o.TaskID == task.id {
				tried := o.Delivery
				tried.Attempts++
				tried.DueAt = tried.DueAt.Add(time.Minute)
				return settle(outbox, o.Delivery, tried)
			}
		}
		return err
	}
}

// The changes of a callback.
var (
	deliverIt = change{"delivery", settleChange(func(o *Outbox, d, _ callback.Delivery) error {
		_, err := o.Delivered(context.Background(), d)
		return err
	})}
	postponeIt = change{"failed delivery", settleChange(func(o *Outbox, d, tried callback.Delivery) error {
		_, err := o.Postpone(context.Background(), d, tried)
		return err
	})}
	giveUpIt = change{"last delivery", settleChange(func(o *Outbox, d, tried callback.Delivery) error {
		_, _, err := o.GiveUp(context.Background(), d, tried)
		return err
	})}
	redeliverIt = change{"redelivery", func(f *changeFixture, task changed) error {
		return NewOutbox(f.db).Redeliver(context.Background(), countTenant, heldEvent(f.db, task.id))
	}}
)

// heldEvent returns the ID of the event that the outbox holds of a task, or one
// that nothing has when there is none.
func heldEvent(db *DB, taskID string) string {
	it, err := db.Iter([]byte(pOutboxBody), prefixUpper([]byte(pOutboxBody)))
	if err != nil {
		panic(err)
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		if id := string(it.Key()[len(pOutboxBody):]); strings.HasSuffix(id, "-"+taskID) {
			return id
		}
	}
	return "evt-0000000000000000-" + taskID
}

// callbackStates are the states of a callback whose task is in the dead-letter
// queue, and what can happen to the two of them.
var callbackStates = []taskState{
	{"its callback is pending", callbackOwed, []change{deliverIt, postponeIt, giveUpIt, redeliverIt, requeueIt, deleteIt, purgeDead, forgetIt}},
	{
		"its callback was given up",
		func(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
			t.Helper()
			task := callbackOwed(t, f, cmd)
			if err := giveUpIt.run(f, changed{task.ID, cmd}); err != nil {
				t.Fatal(err)
			}
			return task
		},
		[]change{deliverIt, redeliverIt, requeueIt, deleteIt, purgeDead, forgetIt},
	},
}

func callbackOwed(t *testing.T, f *changeFixture, cmd domain.Command) *domain.Task {
	t.Helper()
	task := f.claimNew(t, cmd)
	finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
	return task
}

// sentEvent is what the tests read of a callback.
type sentEvent struct {
	ID         string        `json:"id"`
	Type       callback.Type `json:"type"`
	OccurredAt time.Time     `json:"occurredAt"`
	TenantID   string        `json:"tenantId"`
	Task       struct {
		ID       string            `json:"id"`
		Command  domain.Command    `json:"command"`
		Status   domain.TaskStatus `json:"status"`
		Attempts int               `json:"attempts"`
		Metadata map[string]string `json:"metadata"`
	} `json:"task"`
	Result         map[string]any    `json:"result"`
	Error          string            `json:"error"`
	ContentExpired bool              `json:"contentExpired"`
	TaskID         string            `json:"taskId"`
	Status         domain.TaskStatus `json:"status"`
}

func readEvent(t *testing.T, body []byte) sentEvent {
	t.Helper()
	var event sentEvent
	if err := json.Unmarshal(body, &event); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return event
}

// statusOf is the status that an event of this type shows.
var statusOf = map[callback.Type]domain.TaskStatus{
	callback.TaskCompleted: domain.StatusCompleted, callback.TaskFailed: domain.StatusFailed, callback.TaskDeadLettered: domain.StatusFailed,
	callback.TaskCancelled: domain.StatusCancelled, callback.TaskExpired: callback.StatusExpired,
}

func TestEveryEndingHasItsEvent(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	covered := map[string]bool{}
	t.Run("endings", func(t *testing.T) {
		for _, ending := range endings {
			t.Run(ending.name, func(t *testing.T) {
				t.Parallel()
				f := newEndingFixture(t, true)
				task := ending.from(t, f)
				before := f.stored(t, task.ID)
				if n := outboxKeys(t, f.db); n != 0 {
					t.Fatalf("the outbox has %d keys before the task has ended", n)
				}
				if err := ending.end(f.changeFixture, changed{id: task.ID, cmd: task.Command}); err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				maps.Copy(covered, f.callers)
				mu.Unlock()
				if len(f.reported) != 0 {
					t.Errorf("the store has left %+v to somebody else", f.reported)
				}
				if ending.want != "" {
					f.expectEvent(t, before, ending.want, ending.failure, ending.result)
				} else if len(f.noted) != 0 || outboxKeys(t, f.db) != 0 {
					t.Errorf("the producer hears of %+v", pendingOf(t, f.outbox))
				}
			})
		}
	})
	checkEndingsCovered(t, covered)
}

// expectEvent checks that the store owes one callback, which tells how the task
// ended that was like before until then.
func (f *endingFixture) expectEvent(t *testing.T, before *domain.Task, want callback.Type, failure string, result bool) {
	t.Helper()
	expired, keys := want == callback.TaskExpired, 2 // the entry and the event
	if before.ExpiresAt != nil && !expired {
		keys = 3 // and the event without its content
	}
	owed := pendingOf(t, f.outbox)
	if len(owed) != 1 || outboxKeys(t, f.db) != keys {
		t.Fatalf("the outbox has %d callbacks in %d keys, want one in %d", len(owed), outboxKeys(t, f.db), keys)
	}
	d := owed[0]
	if len(f.noted) != 1 || f.noted[0].Lane != d.Lane() || f.noted[0].DueAt.After(d.DueAt) {
		t.Errorf("announced %+v, want the lane of %+v", f.noted, d.Delivery)
	}
	if d.ID != callback.EventID(before) || d.Type != want || d.Webhook != endingHook || d.TaskID != before.ID || !d.TaskCreatedAt.Equal(before.CreatedAt) || d.Attempts != 0 {
		t.Errorf("the callback is %+v, want %s of %s", d.Delivery, want, callback.EventID(before))
	}
	event := readEvent(t, d.Body)
	if event.ID != d.ID || event.Type != want || event.Error != failure || event.TenantID != countTenant {
		t.Errorf("the event is %s", d.Body)
	}
	if event.Task.ID != before.ID || event.TaskID != before.ID || event.Task.Command != before.Command || event.Task.Attempts != before.Attempts {
		t.Errorf("the event tells of another task: %s", d.Body)
	}
	if status := statusOf[want]; event.Task.Status != status || event.Status != status {
		t.Errorf("the event has the status %s, want %s", event.Status, status)
	}
	if event.ContentExpired != expired || (event.Task.Metadata["note"] == endingNote) == expired {
		t.Errorf("the event of a task whose deadline has passed (%v) is %s", expired, d.Body)
	}
	if (event.Result["task"] == before.ID) != result || (event.Result != nil) != result {
		t.Errorf("the event has the result %v, want one: %v", event.Result, result)
	}
	if !event.OccurredAt.Equal(d.OccurredAt) || event.OccurredAt.After(d.DueAt) || want == callback.TaskExpired && !event.OccurredAt.Equal(*before.ExpiresAt) {
		t.Errorf("the task ended at %s, and the callback is due at %s", event.OccurredAt, d.DueAt)
	}
	if strings.Contains(string(d.Body), "s3cret") || strings.Contains(string(d.Body), "for the worker only") {
		t.Errorf("the event tells the webhook or the payload: %s", d.Body)
	}
}

// checkEndingsCovered looks in the source for every function that ends a task, or
// calls one that does. Each of them must have been at work in the test above, so a
// new way to end a task fails here until it has a row in endings, and an event.
func checkEndingsCovered(t *testing.T, covered map[string]bool) {
	t.Helper()
	calls := packageCalls(t)
	ends := map[string]bool{"eventOf": true}
	var missing []string
	for grown := true; grown; {
		grown = false
		for function, called := range calls {
			_, name, _ := strings.Cut(function, ").")
			if ends[name] || !slices.ContainsFunc(called, func(callee string) bool { return ends[callee] }) {
				continue
			}
			ends[name], grown = true, true
			// MoveDueDelayed is the move of the tasks without a tenant.
			if !covered[function] && name != "MoveDueDelayed" {
				missing = append(missing, function)
			}
		}
	}
	if len(ends) < 10 {
		t.Fatalf("only %v end tasks: the search does not work", slices.Sorted(maps.Keys(ends)))
	}
	if slices.Sort(missing); len(missing) > 0 {
		t.Errorf("no row of endings ends a task through %s", strings.Join(missing, ", "))
	}
}

// packageCalls returns the names that every method of this package calls, by the
// method. Those of the sharded repositories only choose a shard.
func packageCalls(t *testing.T) map[string][]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string][]string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Recv == nil {
				continue
			}
			receiver, ok := function.Recv.List[0].Type.(*ast.StarExpr)
			if !ok || strings.HasPrefix(fmt.Sprint(receiver.X), "Sharded") {
				continue
			}
			name := fmt.Sprintf("(*%s).%s", receiver.X, function.Name.Name)
			ast.Inspect(function, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if callee, ok := call.Fun.(*ast.SelectorExpr); ok {
						calls[name] = append(calls[name], callee.Sel.Name)
					}
				}
				return true
			})
		}
	}
	return calls
}

// TestATaskWithoutAWebhookCostsNothing: the store writes the same keys in as many
// commits as without an outbox, and does not even ask whether there is one.
func TestATaskWithoutAWebhookCostsNothing(t *testing.T) {
	t.Parallel()
	for _, ending := range endings {
		t.Run(ending.name, func(t *testing.T) {
			t.Parallel()
			run := func(outbox bool, webhook string) (commits int64, keys int, f *endingFixture) {
				f = newEndingFixture(t, outbox)
				f.webhook = webhook
				task := ending.from(t, f)
				n := countWrites(f.db)
				if err := ending.end(f.changeFixture, changed{id: task.ID, cmd: task.Command}); err != nil {
					t.Fatal(err)
				}
				for key := range storeContents(t, f.db) {
					// A task has a second retention entry when it changed in
					// another second than it was created.
					if !strings.HasPrefix(key, pTTL) {
						keys++
					}
				}
				return n.Load(), keys, f
			}
			commits, keys, _ := run(false, "")
			if n, k, f := run(true, ""); n != commits || k != keys || f.asked != 0 || outboxKeys(t, f.db) != 0 || len(f.noted) != 0 {
				t.Errorf("%d commits, %d keys, asked %d times; without an outbox %d and %d", n, k, f.asked, commits, keys)
			}
			// A webhook adds the keys of its callback, and no commit.
			n, k, f := run(true, endingHook)
			extra := outboxKeys(t, f.db)
			if n != commits || k != keys+extra || (extra > 0) != (ending.want != "") {
				t.Errorf("with a webhook %d commits and %d keys, %d of them in the outbox; without it %d and %d", n, k, extra, commits, keys)
			}
		})
	}
}

// TestWithoutTheOutboxTheCallerIsTold: as long as the cluster keeps no outbox,
// nothing is stored, and whoever ended the task knows that the callback is his.
func TestWithoutTheOutboxTheCallerIsTold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, outbox := range []bool{false, true} {
		f := newEndingFixture(t, outbox)
		held := func() *domain.Task { return inHand(endingCmd)(t, f) }
		deadline := func() *domain.Task { return inHand(absoluteTestTopic)(t, f) }
		submit := func(task *domain.Task, status domain.TaskStatus) (bool, error) {
			finished, err := f.results.Finish(ctx, submissionBy(countWorker, countTenant, task.ID, status))
			return finished.CallbackStored, err
		}
		nack := func(task *domain.Task) (bool, error) {
			returned, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{}, oneOfEach)
			return returned.CallbackStored, err
		}
		cancel := func(task *domain.Task) (bool, error) {
			cancelled, err := f.repo.CancelTask(ctx, cancelOf(task, cancelReason))
			return cancelled.CallbackStored, err
		}
		for name, end := range map[string]func() (bool, error){
			"result":                     func() (bool, error) { return submit(held(), domain.StatusCompleted) },
			"result before the deadline": func() (bool, error) { return submit(deadline(), domain.StatusCompleted) },
			"failed result":              func() (bool, error) { return submit(held(), domain.StatusFailed) },
			"nack":                       func() (bool, error) { return nack(held()) },
			"nack of a cancelled task":   func() (bool, error) { return nack(withdrawn(inHand(endingCmd))(t, f)) },
			"cancel":                     func() (bool, error) { return cancel(unclaimed(endingCmd, 0)(t, f)) },
			"cancel before the deadline": func() (bool, error) { return cancel(unclaimed(absoluteTestTopic, 0)(t, f)) },
		} {
			if stored, err := end(); stored != outbox || err != nil {
				t.Errorf("%s with an outbox %v: the callback is stored %v, %v", name, outbox, stored, err)
			}
		}
		if n := len(pendingOf(t, f.outbox)); (n == 7) != outbox || (n == 0) == outbox {
			t.Errorf("%d callbacks are stored with an outbox %v", n, outbox)
		}
		// No request ends a task whose lease runs out, so the store itself passes
		// the callback on.
		for _, find := range []func(*changeFixture, changed) error{sweepIt.run, repairIt.run} {
			for _, state := range []endingState{inHand(endingCmd), withdrawn(inHand(endingCmd))} {
				f.reported = nil
				task := state(t, f)
				if err := later(find)(f.changeFixture, changed{id: task.ID, cmd: task.Command}); err != nil {
					t.Fatal(err)
				}
				if (len(f.reported) == 0) != outbox || !f.stored(t, task.ID).Status.Finished() {
					t.Errorf("with an outbox %v the store passes on %+v", outbox, f.reported)
				}
			}
		}
	}
}

// TestEventsOfOneTask: one that is requeued from the dead-letter queue has another
// event when it ends again, and one that ended before its deadline has none when
// that passes.
func TestEventsOfOneTask(t *testing.T) {
	t.Parallel()
	f := newEndingFixture(t, true)
	task := inHand(endingCmd)(t, f)
	for range 3 {
		if err := errors.Join(failIt.run(f.changeFixture, changed{task.ID, task.Command}), requeueIt.run(f.changeFixture, changed{task.ID, task.Command})); err != nil {
			t.Fatal(err)
		}
		if again := f.claim(t, endingCmd); again == nil || again.ID != task.ID {
			t.Fatalf("claimed %+v", again)
		}
	}
	if err := completeIt.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
		t.Fatal(err)
	}
	types := map[string]callback.Type{}
	for _, d := range pendingOf(t, f.outbox) {
		types[d.ID] = d.Type
	}
	if got := slices.Sorted(maps.Values(types)); !slices.Equal(got, []callback.Type{callback.TaskCompleted, callback.TaskFailed, callback.TaskFailed, callback.TaskFailed}) {
		t.Fatalf("four ends of a task have the events %v", types)
	}

	f = newEndingFixture(t, true)
	task = inHand(absoluteTestTopic)(t, f)
	if err := errors.Join(failIt.run(f.changeFixture, changed{task.ID, task.Command}), pastDeadline(sweepDeadlines)(f.changeFixture, changed{})); err != nil {
		t.Fatal(err)
	}
	if gone, err := f.db.absoluteTaskRow(task.ID); err != nil || gone != nil {
		t.Fatalf("the deadline has left %+v, %v", gone, err)
	}
	if owed := pendingOf(t, f.outbox); len(owed) != 1 || owed[0].Type != callback.TaskFailed {
		t.Fatalf("a task that failed before its deadline has the events %+v", owed)
	}
}

// TestACopyOfADeadLetterHasNoCallback: the producer hears of the task it created,
// and not of the one that the server makes of it for a dead-letter topic.
func TestACopyOfADeadLetterHasNoCallback(t *testing.T) {
	t.Parallel()
	f := newPolicyFixture(t)
	f.webhook = endingHook
	f.db.SetCallbackOutbox(func() bool { return true })
	f.topic(t, "bills-dlq", queuetopic.Policy{})
	f.topic(t, "bills", queuetopic.Policy{DeadLetterTopicRef: "bills-dlq"})
	outbox, task := NewOutbox(f.db), f.claimNew(t, "bills")
	finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
	copied := f.claim(t, "bills-dlq")
	if copied == nil || copied.DeadLetter == nil || copied.DeadLetter.TaskID != task.ID || copied.Webhook != "" {
		t.Fatalf("the copy is %+v", copied)
	}
	finishAs(t, f.results, countWorker, countTenant, copied.ID, domain.StatusCompleted)
	if owed := pendingOf(t, outbox); len(owed) != 1 || owed[0].TaskID != task.ID || owed[0].Type != callback.TaskFailed {
		t.Fatalf("pending are %+v, want the end of the first task", owed)
	}
}

// TestADeadlineIsToldOnce: two sweeps that met the same row do not both tell of it.
func TestADeadlineIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newEndingFixture(t, true)
	task := unclaimed(absoluteTestTopic, 0)(t, f)
	f.skew += 2 * time.Hour
	for range 2 {
		if _, err := f.db.purgeAbsoluteRows([]*domain.Task{task}); err != nil {
			t.Fatal(err)
		}
	}
	if owed := pendingOf(t, f.outbox); len(owed) != 1 || len(f.noted) != 1 {
		t.Fatalf("pending are %+v, announced %+v", owed, f.noted)
	}
}

// TestAPendingCallbackOutlivesItsTask: whatever becomes of the task afterwards,
// its producer hears how it ended, in the words of that moment.
func TestAPendingCallbackOutlivesItsTask(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end   change
		after []change
	}{
		"requeued":             {failIt, []change{requeueIt}},
		"requeued and deleted": {failIt, []change{requeueIt, deleteIt}},
		"requeued with others": {failIt, []change{requeueAll, purgeReady}},
		"deleted":              {completeIt, []change{deleteIt}},
		"purged":               {failIt, []change{purgeDead}},
		"retired":              {completeIt, []change{forgetIt}},
		"cleaned up":           {failIt, []change{{"cleanup", tenantCleanUp}}},
	} {
		f := newEndingFixture(t, true)
		task := inHand(endingCmd)(t, f)
		if err := tc.end.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
			t.Fatal(err)
		}
		before := pendingOf(t, f.outbox)
		for _, next := range tc.after {
			if err := next.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
				t.Fatalf("%s: %s: %v", name, next.name, err)
			}
		}
		if ended, err := f.db.absoluteTaskRow(task.ID); err != nil || ended != nil && ended.Status.Finished() {
			t.Fatalf("%s: the task is still %+v, %v", name, ended, err)
		}
		after := pendingOf(t, f.outbox)
		if len(before) != 1 || len(after) != 1 || after[0].Delivery != before[0].Delivery || string(after[0].Body) != string(before[0].Body) {
			t.Errorf("%s: pending are %+v, before %+v", name, after, before)
		}
	}
}

// TestACallbackThatWasGivenUpGoesWithItsTask, on every way that removes a finished
// task, and stays on the one that does not.
func TestACallbackThatWasGivenUpGoesWithItsTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		cmd   domain.Command
		after change
		left  int
	}{
		{endingCmd, deleteIt, 0},
		{endingCmd, purgeDead, 0},
		{endingCmd, forgetIt, 0},
		{endingCmd, change{"cleanup", tenantCleanUp}, -1}, // of the neighbor, too
		{absoluteTestTopic, change{"deadline", pastDeadline(sweepDeadlines)}, 0},
		{absoluteTestTopic, change{"deadline found by the retention sweep", pastDeadline(retainIt.run)}, 0},
		{endingCmd, requeueIt, 1},
	} {
		f := newEndingFixture(t, true)
		// The callbacks of a neighbor stay, whatever happens to the task alone.
		other := inHand("other")(t, f)
		task := inHand(tc.cmd)(t, f)
		for _, ended := range []*domain.Task{other, task} {
			if err := failIt.run(f.changeFixture, changed{ended.ID, ended.Command}); err != nil {
				t.Fatal(err)
			}
		}
		for _, owed := range pendingOf(t, f.outbox) {
			if _, kept, err := f.outbox.GiveUp(ctx, owed.Delivery, owed.Delivery); err != nil || !kept {
				t.Fatalf("give up: %v, %v", kept, err)
			}
		}
		if err := tc.after.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
			t.Fatalf("%s: %v", tc.after.name, err)
		}
		backlog, err := f.outbox.Backlog(ctx)
		if err != nil || backlog.Failed != 1+tc.left || outboxKeys(t, f.db) != 2*(1+tc.left) {
			t.Errorf("%s: %+v and %d keys are left, %v", tc.after.name, backlog, outboxKeys(t, f.db), err)
		}
	}
}

// TestOneEndingCommittedTwice: a commit with an unknown outcome takes effect after
// all, and the worker has tried again meanwhile. The producer gets one event.
func TestOneEndingCommittedTwice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newEndingFixture(t, true)
	task := f.stored(t, inHand(endingCmd)(t, f).ID)
	for i := range 2 {
		b := f.db.Batch()
		ended := *task
		_, err := f.db.stageCompletion(b, &ended, submissionBy(countWorker, countTenant, task.ID, domain.StatusCompleted), "", f.repo.now().Add(time.Duration(i)*time.Second))
		if err = errors.Join(err, f.db.CommitBatch(b), b.Close()); err != nil {
			t.Fatal(err)
		}
	}
	owed := pendingOf(t, f.outbox)
	if len(owed) != 2 || owed[0].ID != owed[1].ID {
		t.Fatalf("pending are %+v, want one event twice", owed)
	}
	if settled, err := f.outbox.Delivered(ctx, owed[0].Delivery); !settled || err != nil {
		t.Fatalf("delivered: %v, %v", settled, err)
	}
	if owed := pendingOf(t, f.outbox); len(owed) != 0 {
		t.Fatalf("an event that has arrived is still owed: %+v", owed)
	}
	if n := outboxKeys(t, f.db); n != 0 {
		t.Fatalf("%d keys are left", n)
	}
}

// TestAReadThatFailsHidesNoEnd: a snapshot replaces the state while the node reads
// it, whichever read that is. Whoever tries again finds the task as it was, or it has
// ended and its producer hears of it.
func TestAReadThatFailsHidesNoEnd(t *testing.T) {
	t.Parallel()
	for _, ending := range endings {
		t.Run(ending.name, func(t *testing.T) {
			t.Parallel()
			for n, failed := int64(1), true; failed && !t.Failed(); n++ {
				f := newEndingFixture(t, true)
				task := ending.from(t, f)
				before, ended := f.stored(t, task.ID), changed{id: task.ID, cmd: task.Command}
				heal := failLook(n, f.db)
				first := ending.end(f.changeFixture, ended)
				if failed = heal(); first != nil && !errors.Is(first, domain.ErrLeaderUnavailable) {
					t.Errorf("read %d fails: %v", n, first)
				}
				// A sweep only logs that it has failed. A result is refused when the first
				// one counts.
				if again := ending.end(f.changeFixture, ended); first != nil && again != nil {
					t.Errorf("once more after read %d has failed: %v", n, again)
				}
				// One that did not get into a commit may be announced all the same: then
				// somebody looks for it and finds nothing.
				if n := len(f.noted); n > 1 {
					f.noted = f.noted[n-1:]
				}
				if ending.want != "" {
					f.expectEvent(t, before, ending.want, ending.failure, ending.result)
				} else if outboxKeys(t, f.db) != 0 {
					t.Errorf("after read %d has failed the producer hears of %+v", n, pendingOf(t, f.outbox))
				}
				if len(f.reported) != 0 {
					t.Errorf("after read %d has failed the store leaves %+v to somebody else", n, f.reported)
				}
				if t.Failed() {
					t.Logf("read %d has failed", n)
				}
			}
		})
	}
}

// TestAReadThatFailsLosesNoCallback: what happens to a callback after the end of its
// task leaves the same behind, also when a read fails first.
func TestAReadThatFailsLosesNoCallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		givenUp bool
		run     func(f *endingFixture, d, tried callback.Delivery) error
	}{
		"it is read": {false, func(f *endingFixture, _, _ callback.Delivery) error {
			_, err := readPending(f.outbox)
			return err
		}},
		"it arrives": {false, func(f *endingFixture, d, _ callback.Delivery) error {
			_, err := f.outbox.Delivered(ctx, d)
			return err
		}},
		"it does not arrive": {false, func(f *endingFixture, d, tried callback.Delivery) error {
			_, err := f.outbox.Postpone(ctx, d, tried)
			return err
		}},
		"it is given up": {false, func(f *endingFixture, d, tried callback.Delivery) error {
			_, _, err := f.outbox.GiveUp(ctx, d, tried)
			return err
		}},
		"it is sent again": {true, func(f *endingFixture, d, _ callback.Delivery) error {
			return f.outbox.Redeliver(ctx, countTenant, d.ID)
		}},
		"its task is deleted": {true, func(f *endingFixture, d, _ callback.Delivery) error {
			return deleteIt.run(f.changeFixture, changed{d.TaskID, d.Command})
		}},
		"its task is past the deadline": {true, func(f *endingFixture, _, _ callback.Delivery) error {
			return pastDeadline(sweepDeadlines)(f.changeFixture, changed{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var want []string // what is left when no read fails, which is the first run
			for n, failed := int64(0), true; failed || n == 1; n++ {
				f := newEndingFixture(t, true)
				task := inHand(absoluteTestTopic)(t, f)
				if err := failIt.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
					t.Fatal(err)
				}
				d := pendingOf(t, f.outbox)[0].Delivery
				tried := d
				tried.Attempts++
				tried.DueAt = d.DueAt.Add(time.Minute)
				if tc.givenUp {
					if _, kept, err := f.outbox.GiveUp(ctx, d, tried); err != nil || !kept {
						t.Fatalf("give up: %v, %v", kept, err)
					}
				}
				heal := failLook(n, f.db)
				first := tc.run(f, d, tried)
				failed = heal()
				if again := tc.run(f, d, tried); first != nil && (again != nil || !errors.Is(first, domain.ErrLeaderUnavailable)) {
					t.Errorf("read %d fails: %v, and once more: %v", n, first, again)
				}
				left := takeCallbacks(t, f.db)
				if n == 0 {
					want = left
				}
				if !slices.Equal(left, want) {
					t.Errorf("after read %d has failed there is %q, want %q", n, left, want)
				}
			}
			t.Logf("left is %q", want)
		})
	}
}

// TestACallbackContinuesTheTraceOfItsTask: from the request that brought the
// result, if that is a part of it.
func TestACallbackContinuesTheTraceOfItsTask(t *testing.T) {
	t.Parallel()
	const (
		created   = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
		submitted = "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01"
		stranger  = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	)
	for from, want := range map[string]string{submitted: submitted, stranger: created, "": created} {
		f := newEndingFixture(t, true)
		task := f.stored(t, inHand(endingCmd)(t, f).ID)
		task.TraceParent = created
		if err := f.db.rewriteTask(context.Background(), task); err != nil {
			t.Fatal(err)
		}
		s := submissionBy(countWorker, countTenant, task.ID, domain.StatusCompleted)
		s.TraceParent = from
		if _, err := f.results.Finish(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		if owed := pendingOf(t, f.outbox); len(owed) != 1 || owed[0].TraceParent != want {
			t.Errorf("a result submitted in %q: the callback continues %+v, want %q", from, owed, want)
		}
	}
}
