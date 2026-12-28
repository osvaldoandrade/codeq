package pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	gateTenant  = "tenant-a"
	gateCommand = domain.Command("SYNC")
	gateWorker  = "w1"
)

// replicatedLog is what a Raft group has committed, in order.
type replicatedLog struct {
	mu      sync.Mutex
	entries [][]byte
}

func (l *replicatedLog) append(repr []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, bytes.Clone(repr))
}

func (l *replicatedLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// leadershipFeed is the LeaderObservation of a fake voter. The repository over
// the voter looks at the leadership once before it listens here, in a goroutine
// that may run late. A test that has changed the leadership by then is heard
// although it has sent nothing, so it waits for the listener first.
type leadershipFeed struct {
	observe   chan bool
	listening chan struct{}
	first     sync.Once
}

func newLeadershipFeed(t *testing.T) *leadershipFeed {
	t.Helper()
	f := &leadershipFeed{observe: make(chan bool), listening: make(chan struct{})}
	t.Cleanup(func() { close(f.observe) })
	return f
}

func (f *leadershipFeed) LeaderObservation() <-chan bool {
	f.first.Do(func() { close(f.listening) })
	return f.observe
}

// awaitListener returns once the repository has had its look. From then on it
// hears only what the test sends.
func (f *leadershipFeed) awaitListener(t *testing.T) {
	t.Helper()
	select {
	case <-f.listening:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("no repository listens to the leadership of the voter")
	}
}

// logReplicator is one voter over a replicatedLog. Like a Raft voter it
// applies the entries in order, and a voter that has just won an election
// may lead with entries it has not applied yet: a barrier applies them, and
// so does its own next write, which comes after them in the log.
type logReplicator struct {
	*leadershipFeed
	db       *pebbledb.DB
	log      *replicatedLog
	leading  atomic.Bool
	epoch    atomic.Uint64
	barriers atomic.Int64

	mu      sync.Mutex
	applied int
	// onBarrier, when set, runs before a barrier applies the log; an error
	// fails the barrier. afterBarrier runs when the barrier is done, before
	// its caller hears of it.
	onBarrier    func() error
	afterBarrier func()

	// deposed says that the others have elected another leader, which this
	// voter has not heard of: it leads until it asks them or tries to write.
	deposed atomic.Bool
	// alone says that the voter is the only one of its group.
	alone atomic.Bool
	// rounds counts the times the voter asked the others whether it leads.
	rounds atomic.Int64
	// onConfirm, when set, runs while the voter asks them.
	onConfirm func()
	// afterEpoch, when set, runs each time somebody has read the term of the
	// voter, before the reader goes on with it.
	afterEpoch func()
	// afterWrite, when set, runs when a majority has taken a write, before
	// the writer hears of it.
	afterWrite func()
}

func (r *logReplicator) IsLeader() bool         { return r.leading.Load() }
func (r *logReplicator) LeaderHTTPAddr() string { return "http://the-leader" }

func (r *logReplicator) LeadershipEpoch() uint64 {
	epoch := r.epoch.Load()
	if r.afterEpoch != nil {
		r.afterEpoch()
	}
	return epoch
}

func (r *logReplicator) Barrier(context.Context) error {
	r.barriers.Add(1)
	if r.onBarrier != nil {
		if err := r.onBarrier(); err != nil {
			return err
		}
	}
	err := r.catchUp()
	if r.afterBarrier != nil {
		r.afterBarrier()
	}
	return err
}

// ConfirmLeadership asks the others, who know whether they have elected
// another leader.
func (r *logReplicator) ConfirmLeadership(context.Context) error {
	r.rounds.Add(1)
	if r.onConfirm != nil {
		r.onConfirm()
	}
	if r.deposed.Load() {
		r.leading.Store(false)
	}
	if !r.leading.Load() {
		return ErrNotLeader
	}
	return nil
}

func (r *logReplicator) SoleVoter() bool { return r.alone.Load() }

func (r *logReplicator) Replicate(repr []byte) error {
	_, err := r.ReplicateIn(repr)
	return err
}

// ReplicateIn writes in the leadership the voter holds when it is called.
func (r *logReplicator) ReplicateIn(repr []byte) (uint64, error) {
	term := r.epoch.Load()
	// The others refuse the entries of a leader they have replaced.
	if r.deposed.Load() {
		r.leading.Store(false)
	}
	if !r.leading.Load() {
		return 0, ErrNotLeader
	}
	r.log.append(repr)
	err := r.catchUp()
	if r.afterWrite != nil {
		r.afterWrite()
	}
	return term, err
}

// catchUp applies every entry of the log this voter has not applied yet.
func (r *logReplicator) catchUp() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log.mu.Lock()
	entries := r.log.entries[r.applied:]
	r.log.mu.Unlock()
	for _, entry := range entries {
		b := r.db.NewBatch()
		err := b.SetRepr(bytes.Clone(entry))
		if err == nil {
			err = b.Commit(pebbledb.NoSync)
		}
		_ = b.Close()
		if err != nil {
			return err
		}
		r.applied++
	}
	return nil
}

// voter is one node of a failover: its store, its place in the log and
// everything the server builds on the store.
type voter struct {
	db        *DB
	repl      *logReplicator
	tasks     *TaskRepository
	results   *ResultRepository
	subs      repository.SubscriptionRepository
	schedules *ScheduleStore
	topics    *TopicStore
	scheduler services.SchedulerService
	submit    services.ResultsService
}

func newVoter(t *testing.T, log *replicatedLog) *voter {
	t.Helper()
	db := openTestDB(t)
	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: db.Raw(), log: log}
	db.AttachReplicator(repl)
	v := serveVoter(db)
	v.repl = repl
	repl.awaitListener(t)
	return v
}

// serveVoter builds on db, already attached to its replicator, what the
// server builds on a shard.
func serveVoter(db *DB) *voter {
	v := &voter{
		db:        db,
		tasks:     NewTaskRepository(db, time.UTC, "fixed", 1, 5),
		results:   NewResultRepository(db, time.UTC),
		subs:      NewSubscriptionRepository(db, time.UTC),
		schedules: NewScheduleStore(db),
		topics:    NewTopicStore(db),
	}
	v.scheduler = services.NewSchedulerService(v.tasks, nil, nil, time.UTC, time.Now, 60, 50, 5, "fixed", 1, 5)
	v.submit = services.NewResultsService(v.results, nil, nil, slog.New(slog.DiscardHandler), time.Now, time.UTC)
	return v
}

// failover is a group of two voters: before leads first, after wins the next
// election.
type failover struct {
	before, after *voter
}

func newFailover(t *testing.T) *failover {
	t.Helper()
	log := &replicatedLog{}
	f := &failover{before: newVoter(t, log), after: newVoter(t, log)}
	f.before.lead(1)
	return f
}

// lead makes the voter win the election of term. Its repositories hear
// nothing about it, as in the first instants of a real leadership.
func (v *voter) lead(term uint64) {
	v.repl.epoch.Store(term)
	v.repl.leading.Store(true)
}

// share lets the next leader apply what the first one has written so far.
// What the first leader writes after it is committed and acknowledged, and
// waits in the log of the next one.
func (f *failover) share(t *testing.T) {
	t.Helper()
	if err := f.after.repl.catchUp(); err != nil {
		t.Fatal(err)
	}
}

func (f *failover) elect() {
	f.before.repl.leading.Store(false)
	f.after.lead(2)
}

func (v *voter) create(t *testing.T, id string) *domain.Task {
	t.Helper()
	task, _, err := v.tasks.EnqueueNamed(context.Background(), id, gateCommand, `{}`, 0, "", 3, time.Time{}, gateTenant)
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return task
}

func (v *voter) claim(t *testing.T, worker string) *domain.Task {
	t.Helper()
	task, ok, err := v.tasks.Claim(context.Background(), worker, []domain.Command{gateCommand}, 60, 10, 3, gateTenant)
	if err != nil || !ok {
		t.Fatalf("claim by %s: ok=%v err=%v", worker, ok, err)
	}
	return task
}

func (v *voter) task(t *testing.T, id string) *domain.Task {
	t.Helper()
	if err := v.repl.catchUp(); err != nil {
		t.Fatal(err)
	}
	task, err := v.tasks.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return task
}

func (v *voter) ready(t *testing.T) int64 {
	t.Helper()
	stats, err := v.tasks.QueueStats(context.Background(), gateCommand, gateTenant)
	if err != nil {
		t.Fatal(err)
	}
	return stats.Ready
}

func completed(worker string) domain.SubmitResultRequest {
	return domain.SubmitResultRequest{WorkerID: worker, TenantID: gateTenant, Status: domain.StatusCompleted, Result: map[string]any{"by": worker}}
}

// gateRun is one run of a gateCase: the leader before the election and the
// one after it.
type gateRun struct {
	t             *testing.T
	before, after *voter
}

func (r *gateRun) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// gateCase is one operation that reads what the store holds and writes
// because of it. first runs on the leader before the election and is applied
// by both voters; acked runs on it too and is still waiting in the log of
// the new leader when act runs there.
type gateCase struct {
	name              string
	first, acked, act func(r *gateRun)
}

// TestNewLeaderDecidesFromItsWholeLog repeats, on a leader that has not
// applied its log yet, what its predecessor acknowledged. Every operation
// must answer as if the store were current (#814).
func TestNewLeaderDecidesFromItsWholeLog(t *testing.T) {
	for _, group := range [][]gateCase{createCases(), leaseCases(), resultCases(), cancelCases(), requestedCases(), adminCases(), catalogCases(), queueStateCases(), subscriptionCases()} {
		for _, tc := range group {
			t.Run(tc.name, func(t *testing.T) {
				f := newFailover(t)
				r := &gateRun{t: t, before: f.before, after: f.after}
				if tc.first != nil {
					tc.first(r)
				}
				f.share(t)
				tc.acked(r)
				f.elect()
				tc.act(r)
			})
		}
	}
}

// tenantKey is the idempotency key the server stores for the one a client of
// gateTenant chose.
func tenantKey(key string) string { return coretask.TenantIdempotencyKey(gateTenant, key) }

func createCases() []gateCase {
	keyed := func(r *gateRun, v *voter, idempotencyKey, deduplicationKey string) *domain.Task {
		r.t.Helper()
		task, err := v.tasks.Enqueue(context.Background(), gateCommand, `{}`, 0, "", 3, idempotencyKey, deduplicationKey, "", time.Time{}, gateTenant)
		r.must(err)
		return task
	}
	sameAs := func(r *gateRun, id string, again *domain.Task) {
		r.t.Helper()
		if want := r.before.task(r.t, id); again.ID != want.ID || !again.CreatedAt.Equal(want.CreatedAt) {
			r.t.Fatalf("the repeated create made %s at %s; the acknowledged task is %s at %s", again.ID, again.CreatedAt, want.ID, want.CreatedAt)
		}
		if n := r.after.ready(r.t); n != 1 {
			r.t.Fatalf("%d entries wait for one task", n)
		}
	}
	var id string
	return []gateCase{
		{
			name:  "create with a task ID",
			acked: func(r *gateRun) { r.before.create(r.t, "t1") },
			act:   func(r *gateRun) { sameAs(r, "t1", r.after.create(r.t, "t1")) },
		},
		{
			name:  "create with an idempotency key",
			acked: func(r *gateRun) { id = keyed(r, r.before, tenantKey("order-1"), "").ID },
			act:   func(r *gateRun) { sameAs(r, id, keyed(r, r.after, tenantKey("order-1"), "")) },
		},
		{
			// Releases up to v0.5.15 stored the client's key alone. During a
			// rolling upgrade the previous leader can be one of them.
			name:  "create with an idempotency key an older release stored",
			acked: func(r *gateRun) { id = keyed(r, r.before, "order-2", "").ID },
			act:   func(r *gateRun) { sameAs(r, id, keyed(r, r.after, tenantKey("order-2"), "")) },
		},
		{
			name:  "create with a deduplication key",
			acked: func(r *gateRun) { id = keyed(r, r.before, "", "channel-7").ID },
			act:   func(r *gateRun) { sameAs(r, id, keyed(r, r.after, "", "channel-7")) },
		},
		{
			// The mapping is released by the claim: a new leader that has not
			// applied the claim would join a task that no longer waits.
			name:  "create with a released deduplication key",
			first: func(r *gateRun) { id = keyed(r, r.before, "", "channel-8").ID },
			acked: func(r *gateRun) { r.before.claim(r.t, gateWorker) },
			act: func(r *gateRun) {
				if again := keyed(r, r.after, "", "channel-8"); again.ID == id {
					r.t.Fatalf("the create joined task %s, which a worker holds", again.ID)
				}
			},
		},
	}
}

// heldTask leaves t1 leased to gateWorker on the first leader.
func heldTask(r *gateRun) {
	r.t.Helper()
	r.before.create(r.t, "t1")
	r.before.claim(r.t, gateWorker)
}

func leaseCases() []gateCase {
	ctx := context.Background()
	accepted := func(run func(v *voter) error) func(*gateRun) {
		return func(r *gateRun) {
			r.t.Helper()
			if err := run(r.after); err != nil {
				r.t.Fatalf("the holder of the lease was refused: %v", err)
			}
		}
	}
	return []gateCase{
		{name: "heartbeat", acked: heldTask, act: accepted(func(v *voter) error {
			_, err := v.scheduler.Heartbeat(ctx, "t1", gateWorker, gateTenant, 60)
			return err
		})},
		{name: "progress", acked: heldTask, act: accepted(func(v *voter) error {
			_, err := v.scheduler.ReportProgress(ctx, "t1", gateWorker, gateTenant, json.RawMessage(`{"pct":10}`))
			return err
		})},
		{name: "abandon", acked: heldTask, act: accepted(func(v *voter) error {
			_, err := v.scheduler.Abandon(ctx, "t1", gateWorker, gateTenant)
			return err
		})},
		{name: "defer", acked: heldTask, act: accepted(func(v *voter) error {
			_, err := v.scheduler.DeferTask(ctx, "t1", gateWorker, gateTenant, 30, "no room")
			return err
		})},
		{name: "nack", acked: heldTask, act: accepted(func(v *voter) error {
			_, err := v.scheduler.NackTask(ctx, "t1", gateWorker, gateTenant, coretask.Nack{Reason: "retry"})
			return err
		})},
		{
			name:  "claim",
			first: func(r *gateRun) { r.before.create(r.t, "t1") },
			acked: func(r *gateRun) { r.before.claim(r.t, gateWorker) },
			act: func(r *gateRun) {
				if task, ok, err := r.after.tasks.Claim(ctx, "w2", []domain.Command{gateCommand}, 60, 10, 3, gateTenant); err != nil || ok {
					r.t.Fatalf("a held task was leased again: %+v err=%v", task, err)
				}
			},
		},
	}
}

func resultCases() []gateCase {
	ctx := context.Background()
	// moved gives the task to another worker after the first one lost it.
	moved := func(r *gateRun) {
		_, err := r.before.tasks.Defer(ctx, "t1", gateWorker, gateTenant, coretask.Deferral{}, coretask.Limits{})
		r.must(err)
		r.before.claim(r.t, "w2")
	}
	stillHeldByW2 := func(r *gateRun) {
		r.t.Helper()
		if got := r.after.task(r.t, "t1"); got.Status != domain.StatusInProgress || got.WorkerID != "w2" {
			r.t.Fatalf("the result of a worker without the lease changed the task: %+v", got)
		}
	}
	batch := []domain.BatchSubmitItem{{TaskID: "t1", SubmitResultRequest: completed(gateWorker)}}
	// The repository rewrites the body it reads: progress the previous leader
	// stored must survive the completion.
	progressed := func(r *gateRun) {
		_, err := r.before.tasks.Progress(ctx, "t1", gateWorker, gateTenant, json.RawMessage(`{"pct":90}`))
		r.must(err)
	}
	keepsProgress := func(r *gateRun) {
		r.t.Helper()
		if got := r.after.task(r.t, "t1"); string(got.Progress) != `{"pct":90}` || got.Status != domain.StatusCompleted {
			r.t.Fatalf("progress acknowledged before the election is gone: %+v", got)
		}
	}
	return []gateCase{
		{name: "result", acked: heldTask, act: func(r *gateRun) {
			_, err := r.after.submit.Submit(ctx, "t1", completed(gateWorker))
			r.must(err)
			if got := r.after.task(r.t, "t1"); got.Status != domain.StatusCompleted || got.Attempts != 1 {
				r.t.Fatalf("task after its result: %+v", got)
			}
		}},
		{name: "result of a worker that lost the lease", first: heldTask, acked: moved, act: func(r *gateRun) {
			if _, err := r.after.submit.Submit(ctx, "t1", completed(gateWorker)); err == nil {
				r.t.Error("the result was accepted")
			}
			stillHeldByW2(r)
		}},
		{name: "batch of results", acked: heldTask, act: func(r *gateRun) {
			got, err := r.after.submit.BatchSubmit(ctx, batch)
			if err != nil || len(got) != 1 || got[0].Err != nil {
				r.t.Fatalf("the holder's result was refused: %+v err=%v", got, err)
			}
		}},
		{name: "batch with a result of a worker that lost the lease", first: heldTask, acked: moved, act: func(r *gateRun) {
			got, err := r.after.submit.BatchSubmit(ctx, batch)
			if err == nil && (len(got) != 1 || got[0].Err == nil) {
				r.t.Errorf("the result was accepted: %+v", got)
			}
			stillHeldByW2(r)
		}},
		{name: "completion", first: heldTask, acked: progressed, act: func(r *gateRun) {
			_, err := r.after.results.Finish(ctx, submissionBy(gateWorker, gateTenant, "t1", domain.StatusCompleted))
			r.must(err)
			keepsProgress(r)
		}},
	}
}

const gateCancelReason = "recalled"

func (v *voter) cancel(id string) (coretask.Cancelled, error) {
	return v.tasks.CancelTask(context.Background(), coretask.Cancel{TaskID: id, TenantID: gateTenant, Command: gateCommand, Reason: gateCancelReason})
}

// expectCancelled checks that t1 ended CANCELLED on the new leader and waits
// nowhere.
func (r *gateRun) expectCancelled() {
	r.t.Helper()
	if got := r.after.task(r.t, "t1"); got.Status != domain.StatusCancelled || got.Error != gateCancelReason || got.WorkerID != "" {
		r.t.Fatalf("the task is %+v, want it CANCELLED", got)
	}
	if n := r.after.ready(r.t); n != 0 {
		r.t.Fatalf("%d entries wait for a cancelled task", n)
	}
}

// cancelCases: what a cancel does depends on what the previous leader did with
// the task last.
func cancelCases() []gateCase {
	created := func(r *gateRun) { r.before.create(r.t, "t1") }
	claimed := func(r *gateRun) { r.before.claim(r.t, gateWorker) }
	return []gateCase{
		{name: "cancel of a task that was created", acked: created, act: func(r *gateRun) {
			if got, err := r.after.cancel("t1"); err != nil || !got.Ended {
				r.t.Fatalf("cancel: %+v err=%v", got, err)
			}
			r.expectCancelled()
		}},
		{name: "cancel of a task that was handed out", first: created, acked: claimed, act: func(r *gateRun) {
			if got, err := r.after.cancel("t1"); err != nil || got.Ended {
				r.t.Fatalf("cancel: %+v err=%v", got, err)
			}
			if got := r.after.task(r.t, "t1"); got.Status != domain.StatusInProgress || got.WorkerID != gateWorker || got.CancelRequestedAt == nil {
				r.t.Fatalf("the task a worker holds: %+v", got)
			}
		}},
		{
			name:  "cancel of a task that was given back",
			first: heldTask,
			acked: func(r *gateRun) {
				_, err := r.before.tasks.Defer(context.Background(), "t1", gateWorker, gateTenant, coretask.Deferral{}, coretask.Limits{})
				r.must(err)
			},
			act: func(r *gateRun) {
				if got, err := r.after.cancel("t1"); err != nil || !got.Ended {
					r.t.Fatalf("cancel: %+v err=%v", got, err)
				}
				r.expectCancelled()
			},
		},
		{
			name:  "cancel of a task that was completed",
			first: heldTask,
			acked: func(r *gateRun) {
				_, err := r.before.submit.Submit(context.Background(), "t1", completed(gateWorker))
				r.must(err)
			},
			act: func(r *gateRun) {
				if _, err := r.after.cancel("t1"); !errors.Is(err, domain.ErrTaskAlreadyFinished) {
					r.t.Fatalf("cancel of a completed task: %v", err)
				}
			},
		},
	}
}

// requestedCases: the previous leader took the request to cancel the task that
// a worker holds, and the new one settles it.
func requestedCases() []gateCase {
	ctx := context.Background()
	requested := func(r *gateRun) {
		_, err := r.before.cancel("t1")
		r.must(err)
	}
	ends := func(name string, end func(r *gateRun, v *voter)) gateCase {
		return gateCase{name: name + " after a cancel request", first: heldTask, acked: requested, act: func(r *gateRun) {
			end(r, r.after)
			r.expectCancelled()
		}}
	}
	tells := func(name string, ask func(v *voter) (bool, error)) gateCase {
		return gateCase{name: name + " after a cancel request", first: heldTask, acked: requested, act: func(r *gateRun) {
			if told, err := ask(r.after); err != nil || !told {
				r.t.Fatalf("the worker hears cancelRequested=%v err=%v", told, err)
			}
		}}
	}
	stopped := domain.SubmitResultRequest{WorkerID: gateWorker, TenantID: gateTenant, Status: domain.StatusCancelled}
	return []gateCase{
		tells("heartbeat", func(v *voter) (bool, error) {
			extended, err := v.scheduler.Heartbeat(ctx, "t1", gateWorker, gateTenant, 60)
			return extended.CancelRequested, err
		}),
		tells("progress", func(v *voter) (bool, error) {
			return v.scheduler.ReportProgress(ctx, "t1", gateWorker, gateTenant, json.RawMessage(`{"pct":10}`))
		}),
		ends("cancelled result", func(r *gateRun, v *voter) {
			_, err := v.submit.Submit(ctx, "t1", stopped)
			r.must(err)
		}),
		ends("batch with a cancelled result", func(r *gateRun, v *voter) {
			got, err := v.submit.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: "t1", SubmitResultRequest: stopped}})
			if err != nil || len(got) != 1 || got[0].Err != nil {
				r.t.Fatalf("the cancelled result was refused: %+v err=%v", got, err)
			}
		}),
		ends("nack", func(r *gateRun, v *voter) {
			_, err := v.scheduler.NackTask(ctx, "t1", gateWorker, gateTenant, coretask.Nack{Reason: "retry"})
			r.must(err)
		}),
		ends("defer", func(r *gateRun, v *voter) {
			_, err := v.scheduler.DeferTask(ctx, "t1", gateWorker, gateTenant, 30, "no room")
			r.must(err)
		}),
		ends("abandon", func(r *gateRun, v *voter) {
			_, err := v.scheduler.Abandon(ctx, "t1", gateWorker, gateTenant)
			r.must(err)
		}),
		ends("end of the lease", func(r *gateRun, v *voter) {
			v.tasks.clock = func() time.Time { return time.Now().Add(time.Hour) }
			if task, ok, err := v.tasks.Claim(ctx, "w2", []domain.Command{gateCommand}, 60, 10, 3, gateTenant); err != nil || ok {
				r.t.Fatalf("a cancelled task was leased again: %+v err=%v", task, err)
			}
		}),
	}
}

func adminCases() []gateCase {
	ctx := context.Background()
	dead := func(r *gateRun) {
		_, _, err := r.before.tasks.EnqueueNamed(ctx, "t1", gateCommand, `{}`, 0, "", 1, time.Time{}, gateTenant)
		r.must(err)
		r.before.claim(r.t, gateWorker)
		if returned, err := r.before.tasks.Nack(ctx, "t1", gateWorker, gateTenant, coretask.Nack{Reason: "broken"}, coretask.Limits{MaxAttempts: 1}); err != nil || !returned.DeadLettered {
			r.t.Fatalf("dead-letter: %+v err=%v", returned, err)
		}
	}
	inTwoDays := time.Now().Add(48 * time.Hour)
	// The ID of a finished task is used again. A store that is behind still
	// holds the finished task, and a sweep would remove the new one.
	finished := func(r *gateRun) {
		heldTask(r)
		_, err := r.before.submit.Submit(ctx, "t1", completed(gateWorker))
		r.must(err)
	}
	reused := func(r *gateRun) {
		if n, err := r.before.tasks.CleanupExpired(ctx, 100, inTwoDays); err != nil || n != 1 {
			r.t.Fatalf("cleanup before the election: %d, %v", n, err)
		}
		r.before.create(r.t, "t1")
	}
	sweep := func(run func(*TaskRepository) (int, error)) func(*gateRun) {
		return func(r *gateRun) {
			r.t.Helper()
			_, err := run(r.after.tasks)
			r.must(err)
			if got := r.after.task(r.t, "t1"); got.Status != domain.StatusPending {
				r.t.Fatalf("the waiting task after the sweep: %+v", got)
			}
		}
	}
	return []gateCase{
		{name: "requeue of a dead-lettered task", acked: dead, act: func(r *gateRun) {
			_, err := r.after.scheduler.RequeueDLQTask(ctx, "t1")
			r.must(err)
		}},
		{name: "requeue of a dead-letter queue", acked: dead, act: func(r *gateRun) {
			if got, err := r.after.scheduler.RequeueDLQ(ctx, gateCommand, gateTenant, 10); err != nil || got.Requeued != 1 {
				r.t.Fatalf("requeue: %+v err=%v", got, err)
			}
		}},
		{
			name:  "delete of a held task",
			first: func(r *gateRun) { r.before.create(r.t, "t1") },
			acked: func(r *gateRun) { r.before.claim(r.t, gateWorker) },
			act: func(r *gateRun) {
				if err := r.after.scheduler.DeleteTask(ctx, "t1"); !errors.Is(err, domain.ErrTaskInProgress) {
					r.t.Fatalf("delete of a task a worker holds: %v", err)
				}
			},
		},
		{
			name:  "purge of a queue with a held task",
			first: func(r *gateRun) { r.before.create(r.t, "t1") },
			acked: func(r *gateRun) { r.before.claim(r.t, gateWorker) },
			act: func(r *gateRun) {
				if got, err := r.after.tasks.PurgeQueue(ctx, gateCommand, gateTenant, domain.QueueStateReady, 10); err != nil || got.Purged != 0 {
					r.t.Fatalf("purge: %+v err=%v", got, err)
				}
				if got := r.after.task(r.t, "t1"); got.Status != domain.StatusInProgress {
					r.t.Fatalf("the held task after the purge: %+v", got)
				}
			},
		},
		{name: "retention sweep", first: finished, acked: reused, act: sweep(func(tasks *TaskRepository) (int, error) {
			return tasks.CleanupExpired(ctx, 100, inTwoDays)
		})},
		{name: "cleanup of a tenant's finished tasks", first: finished, acked: reused, act: sweep(func(tasks *TaskRepository) (int, error) {
			return tasks.CleanupFinished(ctx, gateTenant, 100, inTwoDays)
		})},
	}
}

func catalogCases() []gateCase {
	ctx := context.Background()
	start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	slot := start.Add(time.Minute)
	upsert := func(r *gateRun, v *voter, command string) (schedule.Schedule, bool) {
		r.t.Helper()
		got, created, err := v.schedules.Upsert(ctx, mustSchedule(r.t, gateTenant, "tick", schedule.Spec{Command: command}, start))
		r.must(err)
		return got, created
	}
	created := func(r *gateRun) { upsert(r, r.before, "SYNC") }
	const id = gateTenant + ".tick"
	settled := func(taskID string) schedule.Step {
		run := schedule.Run{Slot: slot, TaskID: taskID, Outcome: schedule.OutcomeFired}
		return schedule.Step{Version: 1, Slot: slot, TaskID: taskID, Next: slot.Add(time.Minute), Runs: []schedule.Run{run}}
	}
	fired := func(r *gateRun) {
		if _, ok, err := r.before.schedules.Advance(ctx, id, settled("task-of-the-slot")); err != nil || !ok {
			r.t.Fatalf("record the slot: applied=%v err=%v", ok, err)
		}
	}
	// upsertTopic stores the topic with a policy that differs per call and
	// returns the version it got.
	upsertTopic := func(r *gateRun, v *voter, maxConsumers int) int64 {
		r.t.Helper()
		got, _, _, err := v.topics.Upsert(ctx, mustTopic(r.t, gateTenant, maxConsumers, testNow))
		r.must(err)
		return got.Version
	}
	return []gateCase{
		{name: "due scan of the schedules", first: created, acked: fired, act: func(r *gateRun) {
			if due, err := r.after.schedules.Due(ctx, slot.Add(time.Second)); err != nil || len(due) != 0 {
				r.t.Fatalf("a slot the previous leader fired is due again: %+v err=%v", due, err)
			}
		}},
		{name: "record of a schedule slot", first: created, acked: fired, act: func(r *gateRun) {
			if _, ok, err := r.after.schedules.Advance(ctx, id, settled("second-task-of-the-slot")); err != nil || ok {
				r.t.Fatalf("a slot was recorded twice: applied=%v err=%v", ok, err)
			}
		}},
		{
			name:  "template of a run by hand",
			first: created,
			acked: func(r *gateRun) { upsert(r, r.before, "SYNC-2") },
			act: func(r *gateRun) {
				if got, err := r.after.schedules.Current(ctx, gateTenant, "tick"); err != nil || got.Spec.Command != "SYNC-2" {
					r.t.Fatalf("a run would use %+v err=%v, want the template stored last", got, err)
				}
			},
		},
		{name: "record of a run by hand", first: created, acked: fired, act: func(r *gateRun) {
			r.must(r.after.schedules.RecordRun(ctx, id, schedule.Run{TaskID: "by-hand", Outcome: schedule.OutcomeManual}))
			got, err := r.after.schedules.Get(ctx, gateTenant, "tick")
			r.must(err)
			if !got.NextRunAt.Equal(slot.Add(time.Minute)) || len(got.RecentRuns) != 2 || got.RecentRuns[1].TaskID != "task-of-the-slot" {
				r.t.Fatalf("the record undid the slot the previous leader fired: %+v", got)
			}
		}},
		{
			name:  "schedule upsert",
			first: created,
			acked: func(r *gateRun) { upsert(r, r.before, "SYNC-2") },
			act: func(r *gateRun) {
				if got, isNew := upsert(r, r.after, "SYNC-3"); isNew || got.Version != 3 {
					r.t.Fatalf("upsert over version 2: created=%v version=%d", isNew, got.Version)
				}
			},
		},
		{
			name:  "topic upsert",
			first: func(r *gateRun) { upsertTopic(r, r.before, 1) },
			acked: func(r *gateRun) { upsertTopic(r, r.before, 2) },
			act: func(r *gateRun) {
				if got := upsertTopic(r, r.after, 3); got != 3 {
					r.t.Fatalf("upsert over version 2 stored version %d", got)
				}
			},
		},
	}
}

func subscriptionCases() []gateCase {
	ctx := context.Background()
	var id string
	subscribe := func(ttl int) func(*gateRun) {
		return func(r *gateRun) {
			sub, err := r.before.subs.Create(ctx, domain.Subscription{TenantID: gateTenant, CallbackURL: "http://worker", EventTypes: []domain.Command{gateCommand}}, ttl)
			r.must(err)
			id = sub.ID
		}
	}
	return []gateCase{
		{name: "subscription heartbeat", acked: subscribe(60), act: func(r *gateRun) {
			_, err := r.after.subs.Heartbeat(ctx, id, gateTenant, 60)
			r.must(err)
		}},
		{
			name:  "subscription sweep",
			first: subscribe(1),
			acked: func(r *gateRun) {
				_, err := r.before.subs.Heartbeat(ctx, id, gateTenant, 3600)
				r.must(err)
			},
			act: func(r *gateRun) {
				if n, err := r.after.subs.CleanupExpired(ctx, 100, time.Now().Add(time.Minute)); err != nil || n != 0 {
					r.t.Fatalf("the sweep removed %d renewed subscriptions, err=%v", n, err)
				}
				_, err := r.after.subs.Get(ctx, id)
				r.must(err)
			},
		},
		{
			name: "notification throttle",
			acked: func(r *gateRun) {
				if ok, err := r.before.subs.AllowNotify(ctx, "s1", 3600); err != nil || !ok {
					r.t.Fatalf("first notification: %v %v", ok, err)
				}
			},
			act: func(r *gateRun) {
				if ok, err := r.after.subs.AllowNotify(ctx, "s1", 3600); err != nil || ok {
					r.t.Fatalf("second notification inside the interval: %v %v", ok, err)
				}
			},
		},
		{
			name: "delivery group rotation",
			acked: func(r *gateRun) {
				if i, err := r.before.subs.NextGroupIndex(ctx, gateCommand, gateTenant, "g1", 2); err != nil || i != 0 {
					r.t.Fatalf("first turn: %d %v", i, err)
				}
			},
			act: func(r *gateRun) {
				if i, err := r.after.subs.NextGroupIndex(ctx, gateCommand, gateTenant, "g1", 2); err != nil || i != 1 {
					r.t.Fatalf("second turn went to member %d, err=%v", i, err)
				}
			},
		},
	}
}

// shardedFailover is a node that leads every shard and the one that takes all
// of them over.
type shardedFailover struct {
	groups        []*failover
	before, after *ShardedTaskRepository
}

func newShardedFailover(t *testing.T, shards int) *shardedFailover {
	t.Helper()
	s := &shardedFailover{}
	var before, after []*TaskRepository
	for range shards {
		f := newFailover(t)
		s.groups = append(s.groups, f)
		before, after = append(before, f.before.tasks), append(after, f.after.tasks)
	}
	s.before, s.after = mustShardedTasks(before), mustShardedTasks(after)
	return s
}

// written counts the entries in the logs of all shards.
func (s *shardedFailover) written() int {
	n := 0
	for _, f := range s.groups {
		n += f.after.repl.log.len()
	}
	return n
}

func createKeyed(repo *ShardedTaskRepository, stored string) (*domain.Task, error) {
	return repo.Enqueue(context.Background(), gateCommand, `{}`, 0, "", 3, stored, "", "", time.Time{}, gateTenant)
}

// With several shards the idempotency key is looked up before the task's
// shard is known. That lookup is behind the gate of the key's shard like any
// other: a follower does not answer it from its own copy, and a new leader
// answers it with the task its predecessor made.
func TestShardedCreateIsDecidedByTheKeysLeader(t *testing.T) {
	s := newShardedFailover(t, 3)
	first := map[string]string{}
	createAll := func(keys ...string) {
		t.Helper()
		for _, key := range keys {
			task, err := createKeyed(s.before, tenantKey(key))
			if err != nil {
				t.Fatal(err)
			}
			first[key] = task.ID
		}
	}

	createAll("a", "b", "c", "d")
	for _, f := range s.groups {
		f.share(t)
	}
	for key := range first {
		if task, err := createKeyed(s.after, tenantKey(key)); !errors.Is(err, ErrNotLeader) {
			t.Fatalf("a node that leads no shard answered key %s with %+v, err=%v", key, task, err)
		}
	}
	createAll("e", "f", "g", "h")
	for _, f := range s.groups {
		f.elect()
	}
	for key, id := range first {
		if task, err := createKeyed(s.after, tenantKey(key)); err != nil || task.ID != id {
			t.Fatalf("key %s: got %+v err=%v, want task %s", key, task, err, id)
		}
	}
}

// legacyKeyElsewhere returns a client key whose mapping an older release put
// on another shard than the one the key hashes to in its tenant form.
func (s *shardedFailover) legacyKeyElsewhere() (key string, legacyShard int) {
	for i := 0; ; i++ {
		key = "order-" + strconv.Itoa(i)
		if legacyShard = s.after.shardOf(key); legacyShard != s.after.shardOf(tenantKey(key)) {
			return key, legacyShard
		}
	}
}

// A key an older release stored is looked up on a second shard. If this node
// leads that shard too, the second lookup waits for the shard's log like the
// first one.
func TestShardedCreateFindsAKeyOfAnOlderRelease(t *testing.T) {
	s := newShardedFailover(t, 3)
	key, _ := s.legacyKeyElsewhere()
	want, err := createKeyed(s.before, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range s.groups {
		f.elect()
	}
	if got, err := createKeyed(s.after, tenantKey(key)); err != nil || got.ID != want.ID {
		t.Fatalf("got %+v err=%v, want task %s", got, err, want.ID)
	}
}

// A shard that cannot catch up gives no answer, which is not the answer that
// the key is unknown: the create fails and makes no second task.
func TestShardedCreateFailsWhenItCannotReadTheKey(t *testing.T) {
	noQuorum := errors.New("no quorum")
	for _, behind := range []string{"the shard of the key", "the shard of the key's older form"} {
		t.Run(behind, func(t *testing.T) {
			s := newShardedFailover(t, 3)
			key, shard := s.legacyKeyElsewhere()
			if _, err := createKeyed(s.before, key); err != nil {
				t.Fatal(err)
			}
			if behind == "the shard of the key" {
				shard = s.after.shardOf(tenantKey(key))
			}
			s.groups[shard].after.repl.onBarrier = func() error { return noQuorum }
			for _, f := range s.groups {
				f.elect()
			}
			written := s.written()
			if got, err := createKeyed(s.after, tenantKey(key)); !errors.Is(err, noQuorum) {
				t.Fatalf("the create answers %+v err=%v", got, err)
			}
			if n := s.written() - written; n != 0 {
				t.Fatalf("a create that failed wrote %d entries", n)
			}
		})
	}
}

// mapAcross makes a task on one shard and the mapping of a key that names it on
// another, as releases did that did not place a task on the shard of its key.
func (s *shardedFailover) mapAcross(t *testing.T, keyShard, taskShard int) (key, id string) {
	t.Helper()
	for i := 0; key == ""; i++ {
		if k := tenantKey(strconv.Itoa(i)); s.before.shardOf(k) == keyShard {
			key = k
		}
	}
	id = s.before.idOnShard(taskShard)
	s.groups[taskShard].before.create(t, id)
	if err := s.groups[keyShard].before.db.Set(KeyIdempo(key), []byte(id)); err != nil {
		t.Fatal(err)
	}
	return key, id
}

// A task whose creation still waits in the log of its shard is not a task that
// is gone: a new leader of both shards answers with it and makes no second one.
func TestReplayAcrossShardsWaitsForTheShardOfTheTask(t *testing.T) {
	s := newShardedFailover(t, 2)
	key, id := s.mapAcross(t, 0, 1)
	for _, f := range s.groups {
		f.elect()
	}
	if task, err := createKeyed(s.after, key); err != nil || task.ID != id {
		t.Fatalf("replay = %+v err=%v, want task %s", task, err, id)
	}
}

// This node need not lead the shard of the task, nor the one of the mapping of
// an older release: a shard led elsewhere is read as it is.
func TestReplayAcrossShardsNeedsOnlyTheKeysLeader(t *testing.T) {
	s := newShardedFailover(t, 2)
	key, id := s.mapAcross(t, 0, 1)
	for _, leading := range []bool{true, false} {
		s.groups[1].before.repl.leading.Store(leading)
		if task, err := createKeyed(s.before, key); err != nil || task.ID != id {
			t.Fatalf("task shard led here: %v; replay = %+v err=%v, want task %s", leading, task, err, id)
		}
	}
}

// A follower decides nothing from its own copy: it names the leader, also for
// a create it could answer with a task it holds.
func TestFollowerAnswersNotLeaderBeforeItReads(t *testing.T) {
	ctx := context.Background()
	f := newFailover(t)
	f.before.create(t, "t1")
	if _, err := f.before.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, tenantKey("order-1"), "", "", time.Time{}, gateTenant); err != nil {
		t.Fatal(err)
	}
	f.before.claim(t, gateWorker)
	f.share(t)
	v := f.after
	for name, run := range map[string]func() error{
		"named create": func() error {
			_, _, err := v.tasks.EnqueueNamed(ctx, "t1", gateCommand, `{}`, 0, "", 3, time.Time{}, gateTenant)
			return err
		},
		"idempotent create": func() error {
			_, err := v.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, tenantKey("order-1"), "", "", time.Time{}, gateTenant)
			return err
		},
		"nack": func() error {
			_, err := v.scheduler.NackTask(ctx, "unknown", gateWorker, gateTenant, coretask.Nack{})
			return err
		},
		"cancel": func() error { _, err := v.cancel("unknown"); return err },
		"result": func() error { _, err := v.submit.Submit(ctx, "unknown", completed(gateWorker)); return err },
		"results": func() error {
			_, err := v.submit.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: "unknown", SubmitResultRequest: completed(gateWorker)}})
			return err
		},
		"due": func() error { _, err := v.schedules.Due(ctx, time.Now()); return err },
		"record of a schedule slot": func() error {
			_, _, err := v.schedules.Advance(ctx, gateTenant+".unknown", schedule.Step{Version: 1})
			return err
		},
		"template of a run by hand": func() error { _, err := v.schedules.Current(ctx, gateTenant, "unknown"); return err },
		"record of a run by hand":   func() error { return v.schedules.RecordRun(ctx, gateTenant+".unknown", schedule.Run{}) },
		"cleanup":                   func() error { _, err := v.tasks.CleanupExpired(ctx, 1, time.Now()); return err },
		"cleanup of a tenant": func() error {
			_, err := v.tasks.CleanupFinished(ctx, gateTenant, 1, time.Now())
			return err
		},
	} {
		var hint domain.LeaderHint
		if err := run(); !errors.As(err, &hint) || hint.LeaderHTTPAddr() != "http://the-leader" {
			t.Errorf("%s on a follower: %v, want a not-leader error with the leader's address", name, err)
		}
	}
	// The leader's sweep removes expired subscriptions; a follower has
	// nothing to report about it every minute.
	if n, err := v.subs.CleanupExpired(ctx, 10, time.Now()); n != 0 || err != nil {
		t.Errorf("subscription sweep on a follower: %d, %v", n, err)
	}
	if n := v.repl.barriers.Load(); n != 0 {
		t.Errorf("a follower asked Raft for %d barriers", n)
	}
}

// The gate costs one barrier per leadership, however many callers wait for
// it and however many come later.
func TestLeaderGateTakesOneBarrierPerLeadership(t *testing.T) {
	f := newFailover(t)
	v := f.before
	release := make(chan struct{})
	v.repl.onBarrier = func() error { <-release; return nil }
	const callers = 16
	errs := make(chan error, callers)
	for i := range callers {
		go func() {
			if i%2 == 0 {
				errs <- v.db.RequireCurrentLeader(context.Background())
				return
			}
			errs <- v.tasks.EnsureLeaderDispatch(context.Background())
		}()
	}
	wait.Until(t, wait.DefaultTimeout, "the barrier", func() bool { return v.repl.barriers.Load() == 1 })

	// A caller that gives up neither gets through nor cancels the others.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.db.RequireCurrentLeader(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled caller got %v", err)
	}
	short, cancelShort := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancelShort()
	if err := v.db.RequireCurrentLeader(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a caller that stopped waiting got %v", err)
	}

	close(release)
	for range callers {
		if err := <-errs; err != nil {
			t.Fatalf("caller: %v", err)
		}
	}
	for range 3 {
		if err := v.tasks.EnsureLeaderDispatch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := v.repl.barriers.Load(); n != 1 {
		t.Fatalf("%d barriers in one leadership", n)
	}
}

// A leadership that is lost and won back has a new log to catch up with. The
// gate notices it from the term, before any notification of the election.
func TestLeaderGateStartsOverInALaterLeadership(t *testing.T) {
	f := newFailover(t)
	f.before.create(t, "warm-up")
	f.elect()
	f.after.create(t, "t1")

	f.after.repl.leading.Store(false)
	f.before.lead(3)
	f.before.create(t, "t1")
	if n := f.before.ready(t); n != 2 {
		t.Fatalf("%d entries wait, want the warm-up task and t1 once", n)
	}
	if got, want := f.before.task(t, "t1"), f.after.task(t, "t1"); !got.CreatedAt.Equal(want.CreatedAt) {
		t.Fatal("the task acknowledged by the leader in between was written again")
	}
}

// A barrier says what the store held when it completed. If the leadership
// changes hands twice before its caller hears of it, it says nothing about
// the leadership this node holds by then.
func TestBarrierCountsOnlyForItsOwnLeadership(t *testing.T) {
	f := newFailover(t)
	v := f.before
	var once sync.Once
	v.repl.afterBarrier = func() {
		once.Do(func() {
			f.elect()
			f.after.create(t, "t1")
			f.after.repl.leading.Store(false)
			v.lead(3)
		})
	}
	got := v.create(t, "t1")
	if want := f.after.task(t, "t1"); !got.CreatedAt.Equal(want.CreatedAt) || v.ready(t) != 1 {
		t.Fatalf("the task acknowledged by the leader in between was written again: %+v", got)
	}
	if n := v.repl.barriers.Load(); n != 2 {
		t.Fatalf("%d barriers for two leaderships", n)
	}
}

// A rebuild that was still scanning when the leadership changed hands twice
// does not count for the new one: its scan may have missed what was
// committed in between.
func TestRebuildCountsOnlyForTheLeadershipItStartedIn(t *testing.T) {
	f := newFailover(t)
	v := f.before
	var once sync.Once
	v.tasks.betweenScans = func() {
		once.Do(func() {
			f.elect()
			f.after.create(t, "t1")
			f.after.repl.leading.Store(false)
			v.lead(3)
		})
	}
	if err := v.tasks.EnsureLeaderDispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if task := v.claim(t, gateWorker); task.ID != "t1" {
		t.Fatalf("claimed %s, want the task committed while another node led", task.ID)
	}
}

// A barrier that fails refuses the caller with the reason and is tried again
// by the next one. When the failure is a lost leadership the caller learns
// who leads.
func TestLeaderGateReportsAFailedBarrier(t *testing.T) {
	f := newFailover(t)
	v := f.before
	failure := errors.New("the log is not applied yet")
	v.repl.onBarrier = func() error { return failure }
	if err := v.db.RequireCurrentLeader(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("gate = %v, want the barrier's failure", err)
	}
	if _, _, err := v.tasks.EnqueueNamed(context.Background(), "t1", gateCommand, `{}`, 0, "", 3, time.Time{}, gateTenant); !errors.Is(err, failure) {
		t.Fatalf("create = %v, want the barrier's failure", err)
	}
	v.repl.onBarrier = func() error { v.repl.leading.Store(false); return failure }
	if err := v.db.RequireCurrentLeader(context.Background()); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("gate after a lost leadership = %v, want not leader", err)
	}
	v.lead(2)
	v.repl.onBarrier = nil
	v.create(t, "t1")
}
