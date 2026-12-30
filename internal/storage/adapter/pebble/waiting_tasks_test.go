package pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// delayedIn is how many delayed tasks repo counts in a queue.
func delayedIn(repo *TaskRepository, cmd domain.Command, tenantID string) int64 {
	return repo.db.waiting.of(cmd, tenantID).Delayed
}

// indexed counts the tasks of every queue in the store itself: those that wait
// with the dead letters, and those in progress.
func indexed(t *testing.T, db *DB) (waiting map[queueRef]WaitingCount, inProgress map[queueRef]int64) {
	t.Helper()
	it, err := db.Iter([]byte(pQueue), prefixUpper([]byte(pQueue)))
	if err != nil {
		t.Fatalf("read the index: %v", err)
	}
	defer it.Close()
	waiting, inProgress = map[queueRef]WaitingCount{}, map[queueRef]int64{}
	for valid := it.First(); valid; valid = it.Next() {
		entry, ok := queuekey.Read(it.Key())
		ref := refOf(domain.Command(entry.Command), string(entry.Tenant))
		n := waiting[ref]
		switch {
		case !ok:
			continue
		case entry.State == domain.QueueStateReady:
			n.Ready++
		case entry.State == domain.QueueStateDelayed:
			n.Delayed++
		case entry.State == domain.QueueStateDLQ:
			n.DeadLetters++
		case entry.State == domain.QueueStateInProgress:
			inProgress[ref]++
			continue
		default:
			continue
		}
		waiting[ref] = n
	}
	return waiting, inProgress
}

// counted returns one of the numbers of every queue. It has those below zero
// too, which Of does not show.
func counted(waiting *WaitingTasks, number func(q *queueCount) WaitingCount) map[queueRef]WaitingCount {
	waiting.mu.Lock()
	defer waiting.mu.Unlock()
	found := map[queueRef]WaitingCount{}
	for ref, q := range waiting.queues {
		if n := number(q); n != (WaitingCount{}) {
			found[ref] = n
		}
	}
	return found
}

// requireCounted fails unless the numbers are those of the index. It is for a
// moment without a create on its way, so no place is taken either.
func requireCounted(t *testing.T, when string, waiting *WaitingTasks, dbs ...*DB) {
	t.Helper()
	all := map[queueRef]WaitingCount{}
	for i, db := range dbs {
		want, inProgress := indexed(t, db)
		got := counted(waiting, func(q *queueCount) WaitingCount { return q.byShard[db.waiting.index] })
		if !maps.Equal(got, want) {
			t.Fatalf("%s: counted %+v in shard %d, its index holds %+v", when, got, i, want)
		}
		if leased := db.Leases.queues(); !maps.Equal(leased, inProgress) {
			t.Fatalf("%s: %+v are leased in shard %d, its index holds %+v", when, leased, i, inProgress)
		}
		for ref, n := range want {
			sum := all[ref]
			all[ref] = WaitingCount{Ready: sum.Ready + n.Ready, Delayed: sum.Delayed + n.Delayed, DeadLetters: sum.DeadLetters + n.DeadLetters}
		}
	}
	if got := counted(waiting, func(q *queueCount) WaitingCount { return q.all }); !maps.Equal(got, all) {
		t.Fatalf("%s: counted %+v, the indexes hold %+v", when, got, all)
	}
	if got := counted(waiting, func(q *queueCount) WaitingCount { return WaitingCount{Ready: q.places} }); len(got) != 0 {
		t.Fatalf("%s: places left taken: %+v", when, got)
	}
}

// ---------------- the property: the count is what the index holds ----------------

// waitingWorld is a node on which a test does at random what clients, workers,
// administrators, the server and time do to tasks.
type waitingWorld struct {
	paths      []string
	replicated bool  // which also opens it to tasks with an absolute deadline
	quota      int64 // of each queue
	clock      atomic.Int64

	waiting   *WaitingTasks
	tasks     *ShardedTaskRepository
	results   *ShardedResultRepository
	publisher *Publisher
	shards    []worldShard

	deadlines atomic.Int64 // tasks with a deadline so far
	mu        sync.Mutex
	claimed   []string // the latest tasks that were claimed
	worked    map[string]int
}

type worldShard struct {
	db     *DB
	repo   *TaskRepository
	reaper *Reaper
	// walk is held while the finished index is walked, which a reaper does in
	// one loop.
	walk   *sync.Mutex
	leader *worldLeader // nil in a standalone node
}

// worldLeader stands in for the Raft group of a shard that this node leads,
// unless follower is set.
type worldLeader struct {
	*electedReplicator
	// barrierErr, when set, is what a barrier ends with.
	barrierErr error
	// before, when set, runs once while the next commit is on its way and the
	// store does not have it yet. Its error refuses the commit. after runs
	// once the store has it and whoever made it does not know yet.
	before func() error
	after  func()
	// unsure, when set, is what every commit ends with, although the store has it.
	unsure error
}

// lose makes the node a follower of the shard and returns once it has noticed.
func (r *electedReplicator) lose(t *testing.T, db *DB) {
	t.Helper()
	r.follower.Store(true)
	r.observe <- false
	wait.Until(t, wait.DefaultTimeout, "the lost shard to be forgotten", func() bool {
		return db.waiting.leadership.Load() == 0
	})
}

func (l *worldLeader) Barrier(ctx context.Context) error {
	if l.barrierErr != nil {
		return l.barrierErr
	}
	return l.electedReplicator.Barrier(ctx)
}

func (l *worldLeader) Replicate(repr []byte) error {
	if hook := l.before; hook != nil {
		l.before = nil
		if err := hook(); err != nil {
			return err
		}
	}
	b := l.db.NewBatch()
	defer b.Close()
	if err := b.SetRepr(bytes.Clone(repr)); err != nil {
		return err
	}
	if err := b.Commit(pebbledb.NoSync); err != nil {
		return err
	}
	if hook := l.after; hook != nil {
		l.after = nil
		hook()
	}
	return l.unsure
}

func newWorldLeader(t *testing.T, db *DB) *worldLeader {
	t.Helper()
	leader := &worldLeader{electedReplicator: &electedReplicator{barrierReplicator: &barrierReplicator{
		ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()},
		leadershipFeed:              newLeadershipFeed(t),
	}}}
	leader.epoch.Store(1)
	db.AttachReplicator(leader)
	return leader
}

func newWaitingWorld(t *testing.T, shards int, replicated bool, quota int64) *waitingWorld {
	t.Helper()
	w := &waitingWorld{replicated: replicated, quota: quota, worked: map[string]int{}}
	w.clock.Store(time.Now().UnixNano())
	for i := range shards {
		w.paths = append(w.paths, filepath.Join(t.TempDir(), fmt.Sprintf("shard%d", i)))
	}
	w.open(t)
	t.Cleanup(w.close)
	return w
}

func (w *waitingWorld) now() time.Time { return time.Unix(0, w.clock.Load()).UTC() }

func (w *waitingWorld) open(t *testing.T) {
	t.Helper()
	w.waiting, w.shards = NewWaitingTasks(limits.Limits{MaxQueuedPerQueue: w.quota}), nil
	var tasks []*TaskRepository
	var results []*ResultRepository
	for _, path := range w.paths {
		db, err := Open(Options{Path: path, FsyncOnCommit: w.replicated})
		if err != nil {
			t.Fatal(err)
		}
		shard := worldShard{db: db, walk: &sync.Mutex{}}
		db.expiryNow = w.now
		db.CountWaitingIn(w.waiting)
		db.SetPolicyDefaults(serverPolicy)
		db.SetTopicPolicyReader(worldTopics)
		if w.replicated {
			shard.leader = newWorldLeader(t, db)
		}
		// A queue of three hints overflows often, and claims have to refill it.
		shard.repo = newTaskRepository(db, time.UTC, "fixed", 1, 5, 3)
		shard.repo.clock = w.now
		shard.repo.reconcile.interval = 0
		shard.reaper = NewReaper(db, time.UTC, slog.Default(), ReaperOptions{
			BackoffPolicy: "fixed", BackoffBaseSeconds: 1, BackoffMaxSeconds: 5, MaxAttemptsDefault: 3, OnDelayed: shard.repo.NoteDelayed,
		})
		shard.reaper.now = w.now
		w.shards = append(w.shards, shard)
		tasks = append(tasks, shard.repo)
		results = append(results, NewResultRepository(db, time.UTC))
	}
	w.tasks, w.results = mustShardedTasks(tasks), mustShardedResults(results)
	topics := NewTopicStore(w.shards[0].db)
	storeTopic(t, topics, mustTopic(t, "tenant-a", 0, testNow))
	for _, name := range worldSubscriptions {
		storeSubscription(t, topics, subscriptionOf(t, "tenant-a", name, 5, testNow))
	}
	w.publisher = NewPublisher(topics, tasks...)
}

func (w *waitingWorld) close() {
	for _, shard := range w.shards {
		_ = shard.db.Close()
	}
}

// flush writes the memtables out. A scan reads the tombstones in them one by one.
func (w *waitingWorld) flush(t *testing.T) {
	t.Helper()
	for _, shard := range w.shards {
		if err := shard.db.Raw().Flush(); err != nil {
			t.Fatal(err)
		}
	}
}

func (w *waitingWorld) dbs() []*DB {
	dbs := make([]*DB, len(w.shards))
	for i, shard := range w.shards {
		dbs[i] = shard.db
	}
	return dbs
}

// worldTopics has the policies of every waitingWorld. The dead letters of one queue
// and of one subscription are copied to another queue of the tenant, and those have
// no copies.
var worldTopics = expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
	topic := queuetopic.Topic{TenantID: tenant, TopicName: name, UpdatedAt: time.Unix(0, 0)}
	switch tenant + "/" + name {
	case "tenant-a/first", "tenant-a/events:audit":
		topic.Policy.DeadLetterTopicRef = "second"
	case "tenant-a/second":
	case "tenant-a/" + absoluteTestTopic:
		topic.Policy = queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 7200}
	default:
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: tenant + "." + name}
	}
	return topic, nil
})

// worldQueues has one command in several tenants, and a tenant with several
// commands, those of its subscriptions among them. The last queue is the one of the
// tasks with a deadline.
var worldQueues = []struct {
	cmd    domain.Command
	tenant string
}{
	{"First", "tenant-a"},
	{"first", "tenant-b"},
	{"first", ""},
	{"second", "tenant-a"},
	{"events:audit", "tenant-a"},
	{"events:billing", "tenant-a"},
	{absoluteTestTopic, "tenant-a"},
}

// worldSubscriptions are those of the topic "events" of tenant-a.
var worldSubscriptions = []string{"audit", "billing"}

func aMessage(r *rand.Rand) string { return fmt.Sprintf("message-%d", r.IntN(8)) }

// aTask names a task, new or old.
func (w *waitingWorld) aTask(r *rand.Rand) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.claimed) > 0 && r.IntN(2) == 0 {
		return w.claimed[r.IntN(len(w.claimed))]
	}
	if n := w.deadlines.Load(); n > 0 && r.IntN(4) == 0 {
		return fmt.Sprintf("deadline-%d", n-r.Int64N(min(n, 6)))
	}
	if r.IntN(4) == 0 {
		return fanout.CopyID(aMessage(r), worldSubscriptions[r.IntN(len(worldSubscriptions))])
	}
	return fmt.Sprintf("task-%d", r.IntN(24))
}

func (w *waitingWorld) noteClaimed(tasks ...*domain.Task) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, task := range tasks {
		w.claimed = append(w.claimed, task.ID)
		if task.DeadLetter != nil {
			w.worked[claimOfACopy]++
		}
	}
	w.claimed = w.claimed[max(0, len(w.claimed)-8):]
}

func (w *waitingWorld) create(r *rand.Rand, id, idempotencyKey string, visibleAt time.Time) error {
	q := worldQueues[r.IntN(len(worldQueues)-1)]
	_, err := w.tasks.Enqueue(context.Background(), q.cmd, `{}`, r.IntN(10), "", 3, idempotencyKey, "", id, visibleAt, q.tenant)
	return err
}

func (w *waitingWorld) soon(r *rand.Rand) time.Time {
	return w.now().Add(time.Duration(1+r.IntN(40)) * time.Second)
}

func (w *waitingWorld) nack(r *rand.Rand, nack coretask.Nack) error {
	id := w.aTask(r)
	task, err := w.tasks.Get(context.Background(), id)
	if err == nil {
		_, err = w.tasks.Nack(context.Background(), id, countWorker, task.TenantID, nack, coretask.Limits{MaxAttempts: 3})
	}
	return err
}

func (w *waitingWorld) finish(r *rand.Rand, status domain.TaskStatus) error {
	id := w.aTask(r)
	task, err := w.tasks.Get(context.Background(), id)
	if err == nil {
		_, err = w.results.Finish(context.Background(), submissionBy(countWorker, task.TenantID, id, status))
	}
	return err
}

// errNothing says that a deed found nothing to do.
var errNothing = domain.ErrNotFound.Withf("nothing to do")

func some(n int, err error) error {
	if err == nil && n == 0 {
		return errNothing
	}
	return err
}

// claimOfACopy is a claim of a task that a dead letter was copied to.
const claimOfACopy = "claim of a copy"

// deed is something that happens to tasks.
type deed struct {
	name string
	do   func(w *waitingWorld, r *rand.Rand) error
}

var worldDeeds = []deed{
	{"create", func(w *waitingWorld, r *rand.Rand) error { return w.create(r, w.aTask(r), "", time.Time{}) }},
	{"create with a delay", func(w *waitingWorld, r *rand.Rand) error { return w.create(r, w.aTask(r), "", w.soon(r)) }},
	{"create with an idempotency key", func(w *waitingWorld, r *rand.Rand) error {
		return w.create(r, "", fmt.Sprintf("key-%d", r.IntN(10)), time.Time{})
	}},
	{"create of a batch", func(w *waitingWorld, r *rand.Rand) error {
		creates := make([]coretask.Create, 2+r.IntN(4))
		for i := range creates {
			q := worldQueues[r.IntN(len(worldQueues)-1)]
			creates[i] = coretask.Create{
				Context: context.Background(), Command: q.cmd, Payload: `{}`, Priority: r.IntN(10), MaxAttempts: 3, TaskID: w.aTask(r), TenantID: q.tenant,
			}
			if r.IntN(3) == 0 {
				creates[i].RunAt = w.soon(r)
			}
		}
		made := 0
		for _, created := range w.tasks.EnqueueMany(creates) {
			var refused *domain.Error
			switch {
			case created.Err == nil:
				made++
			case !errors.As(created.Err, &refused):
				return created.Err
			}
		}
		return some(made, nil)
	}},
	{"publish", func(w *waitingWorld, r *rand.Rand) error {
		m := fanout.Message{ID: aMessage(r), Named: true, TenantID: "tenant-a", Topic: "events", Payload: `{}`}
		if r.IntN(2) == 0 {
			m.VisibleAt = w.soon(r)
		}
		out, err := w.publisher.Publish(context.Background(), m)
		return some(out.Stored, err)
	}},
	{"claim", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		task, ok, err := w.tasks.Claim(context.Background(), countWorker, []domain.Command{q.cmd}, 60, 50, 3, q.tenant)
		if err == nil && ok {
			w.noteClaimed(task)
			return nil
		}
		return some(0, err)
	}},
	{"batch claim", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		tasks, err := w.tasks.ClaimMany(context.Background(), countWorker, []domain.Command{q.cmd}, 60, 1+r.IntN(6), 50, 3, q.tenant)
		w.noteClaimed(tasks...)
		return some(len(tasks), err)
	}},
	{"nack", func(w *waitingWorld, r *rand.Rand) error { return w.nack(r, coretask.Nack{}) }},
	{"nack with a delay", func(w *waitingWorld, r *rand.Rand) error {
		return w.nack(r, coretask.Nack{DelaySeconds: 1 + r.IntN(9)})
	}},
	{"nack for good", func(w *waitingWorld, r *rand.Rand) error { return w.nack(r, coretask.Nack{NotRetryable: true}) }},
	{"defer", func(w *waitingWorld, r *rand.Rand) error {
		id := w.aTask(r)
		task, err := w.tasks.Get(context.Background(), id)
		if err == nil {
			_, err = w.tasks.Defer(context.Background(), id, countWorker, task.TenantID, coretask.Deferral{DelaySeconds: r.IntN(3)}, coretask.Limits{MaxAttempts: 3})
		}
		return err
	}},
	{"claim taken back", func(w *waitingWorld, r *rand.Rand) error {
		task, err := w.tasks.Get(context.Background(), w.aTask(r))
		if err == nil {
			_, err = w.tasks.Release(context.Background(), task, coretask.Limits{MaxAttempts: 3})
		}
		return err
	}},
	{"result", func(w *waitingWorld, r *rand.Rand) error { return w.finish(r, domain.StatusCompleted) }},
	{"failed result", func(w *waitingWorld, r *rand.Rand) error { return w.finish(r, domain.StatusFailed) }},
	{"time", func(w *waitingWorld, r *rand.Rand) error {
		step := time.Duration(r.IntN(25)) * time.Second // a lease lasts 60 s
		switch r.IntN(8) {
		case 0:
			step = 50 * time.Hour // past every retention
		case 1:
			step = 90 * time.Minute // past a deadline
		}
		w.clock.Add(int64(step))
		return nil
	}},
	{"lease sweep", func(w *waitingWorld, r *rand.Rand) error {
		return some(w.shards[r.IntN(len(w.shards))].reaper.sweepLeases(context.Background()))
	}},
	{"retention sweep", func(w *waitingWorld, r *rand.Rand) error {
		shard := w.shards[r.IntN(len(w.shards))]
		byTime, err := shard.reaper.ttlSweep(context.Background())
		if err != nil {
			return err
		}
		shard.walk.Lock()
		defer shard.walk.Unlock()
		byIndex, err := shard.reaper.retentionSweep(context.Background())
		return some(byTime.done+byIndex.done, err)
	}},
	{"cleanup by a tenant", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		return some(w.tasks.CleanupFinished(context.Background(), q.tenant, 10, w.now()))
	}},
	{"move of due tasks", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		return some(w.shards[r.IntN(len(w.shards))].repo.moveDueDelayedForTenant(context.Background(), q.cmd, 5, q.tenant))
	}},
	{"requeue of a dead letter", func(w *waitingWorld, r *rand.Rand) error {
		_, err := w.tasks.RequeueDLQTask(context.Background(), w.aTask(r))
		return err
	}},
	{"requeue of the dead letters", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		out, err := w.tasks.RequeueDLQ(context.Background(), q.cmd, q.tenant, 5)
		if err != nil {
			return err
		}
		return some(out.Requeued, nil)
	}},
	{"delete", func(w *waitingWorld, r *rand.Rand) error {
		return w.tasks.DeleteTask(context.Background(), w.aTask(r))
	}},
	{"cancel", func(w *waitingWorld, r *rand.Rand) error {
		task, err := w.tasks.Get(context.Background(), w.aTask(r))
		if err != nil {
			return err
		}
		cancelled, err := w.tasks.CancelTask(context.Background(), cancelOf(task, cancelReason))
		if err == nil && (task.Status == domain.StatusCancelled || cancelled.Task.Status != domain.StatusCancelled) {
			err = errNothing // a worker holds it, or it was cancelled before
		}
		return err
	}},
	{"purge", func(w *waitingWorld, r *rand.Rand) error {
		q := worldQueues[r.IntN(len(worldQueues))]
		states := []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed, domain.QueueStateDLQ}
		out, err := w.tasks.PurgeQueue(context.Background(), q.cmd, q.tenant, states[r.IntN(len(states))], 1+r.IntN(4))
		if err != nil {
			return err
		}
		return some(out.Purged, nil)
	}},
	{"entry that leads to no task of its queue", func(w *waitingWorld, r *rand.Rand) error {
		q, id := worldQueues[r.IntN(len(worldQueues))], w.aTask(r)
		db := w.shards[w.tasks.shardOf(id)].db
		if r.IntN(2) == 0 {
			return db.Set(KeyDelayed(q.cmd, q.tenant, unixSeconds(w.soon(r)), id), nil)
		}
		return db.Set(KeyPending(q.cmd, q.tenant, r.IntN(10), db.NextSeq(), id), nil)
	}},
}

// replicatedDeeds happen only in a node with Raft.
var replicatedDeeds = []deed{
	{"create with a deadline", func(w *waitingWorld, r *rand.Rand) error {
		visibleAt := time.Time{}
		if r.IntN(2) == 0 {
			visibleAt = w.soon(r)
		}
		ctx := coretask.WithExpiry(context.Background(), w.now().Add(time.Hour))
		id := fmt.Sprintf("deadline-%d", w.deadlines.Add(1))
		_, err := w.tasks.Enqueue(ctx, absoluteTestTopic, `{}`, 3, "", 3, "", "", id, visibleAt, "tenant-a")
		return err
	}},
	{"sweep of the deadlines", func(w *waitingWorld, r *rand.Rand) error {
		return some(w.shards[r.IntN(len(w.shards))].db.sweepAbsolute(context.Background(), 20))
	}},
	{"new leadership", func(w *waitingWorld, r *rand.Rand) error {
		w.shards[r.IntN(len(w.shards))].leader.epoch.Add(1)
		return nil
	}},
}

func (w *waitingWorld) deeds() []deed {
	if w.replicated {
		return append(replicatedDeeds, worldDeeds...)
	}
	return worldDeeds
}

// do lets one deed happen. A refusal is as good as a success. Anything else is
// a failure.
func (w *waitingWorld) do(t *testing.T, d deed, r *rand.Rand) {
	t.Helper()
	err := d.do(w, r)
	var refused *domain.Error
	switch {
	case err == nil:
		w.mu.Lock()
		w.worked[d.name]++
		w.mu.Unlock()
	case errors.As(err, &refused), errors.Is(err, errAbsoluteRetirementTermChanged):
	default:
		t.Errorf("%s: %v", d.name, err)
	}
}

// settle makes sure that the shards are counted: after a new leadership that is
// the work of the next operation.
func (w *waitingWorld) settle(t *testing.T) {
	t.Helper()
	for _, shard := range w.shards {
		if err := shard.repo.ensureLeaderDispatch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// requireEveryDeed fails if the run never managed to do one of them, and so
// says nothing about it.
func (w *waitingWorld) requireEveryDeed(t *testing.T) {
	t.Helper()
	t.Logf("what worked: %v", w.worked)
	for _, d := range w.deeds() {
		if w.worked[d.name] == 0 {
			t.Errorf("the run is not worth much: %q never worked", d.name)
		}
	}
	if w.worked[claimOfACopy] == 0 {
		t.Error("the run is not worth much: no dead letter was copied")
	}
}

var worldModes = map[string]bool{"standalone": false, "with Raft": true}

// The quotas are met now and then, and leave room for the creates to work.
const (
	quotaStepByStep = 12
	quotaAtOnce     = 80
)

// TestWaitingTasksAreWhatTheIndexHolds: whatever happens to the tasks of a node,
// after each step the count of every queue is the number of its entries, and a
// restart counts the same.
func TestWaitingTasksAreWhatTheIndexHolds(t *testing.T) {
	for mode, replicated := range worldModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			w := newWaitingWorld(t, 3, replicated, quotaStepByStep)
			r := rand.New(rand.NewPCG(779, 1))
			deeds := w.deeds()
			for step := range 1500 {
				if step%100 == 99 {
					w.flush(t)
				}
				if !replicated && step%500 == 499 {
					w.close()
					w.open(t)
					requireCounted(t, fmt.Sprintf("restart at step %d", step), w.waiting, w.dbs()...)
				}
				d := deeds[r.IntN(len(deeds))]
				w.do(t, d, r)
				w.settle(t)
				requireCounted(t, fmt.Sprintf("step %d, %s", step, d.name), w.waiting, w.dbs()...)
			}
			w.requireEveryDeed(t)
		})
	}
}

// TestWaitingTasksUnderConcurrentChanges: the same when everything happens at
// once.
func TestWaitingTasksUnderConcurrentChanges(t *testing.T) {
	for mode, replicated := range worldModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			w := newWaitingWorld(t, 2, replicated, quotaAtOnce)
			deeds := w.deeds()
			for round := range 5 {
				w.flush(t)
				var clients sync.WaitGroup
				for client := range 12 {
					clients.Go(func() {
						r := rand.New(rand.NewPCG(uint64(round), uint64(client)))
						for range 120 {
							w.do(t, deeds[r.IntN(len(deeds))], r)
						}
					})
				}
				clients.Wait()
				w.settle(t)
				requireCounted(t, fmt.Sprintf("after round %d", round), w.waiting, w.dbs()...)
			}
			w.requireEveryDeed(t)
		})
	}
}

// ---------------- what chance hardly finds ----------------

// newLedStore is a store with a queue, in the hands of a Raft leader.
func newLedStore(t *testing.T) (*worldShard, *atomic.Int64) {
	t.Helper()
	w := newWaitingWorld(t, 1, true, 0)
	return &w.shards[0], &w.clock
}

// TestTwoRemovalsOfAnEntryCountOnce: an administrator deletes a task while the
// sweep of the deadlines retires it. The sweep does not take the stripe of the
// task, so both remove the entry, and the count goes down by one. If the first
// removal does not happen, the second one counts.
func TestTwoRemovalsOfAnEntryCountOnce(t *testing.T) {
	for name, outcome := range map[string]error{"both commit": nil, "the first one fails": domain.ErrLeaderUnavailable.Withf("the queue of the log is full")} {
		t.Run(name, func(t *testing.T) {
			shard, clock := newLedStore(t)
			ctx := coretask.WithExpiry(context.Background(), time.Unix(0, clock.Load()).Add(time.Hour))
			for _, id := range []string{"expired", "kept"} {
				if _, err := shard.repo.Enqueue(ctx, absoluteTestTopic, `{}`, 0, "", 3, "", "", id, time.Time{}, "tenant-a"); err != nil {
					t.Fatal(err)
				}
				ctx = coretask.WithExpiry(context.Background(), time.Unix(0, clock.Load()).Add(90*time.Minute))
			}

			swept := make(chan error, 1)
			waits := make(chan struct{})
			var once sync.Once
			shard.db.stripes.onWait = func() { once.Do(func() { close(waits) }) }
			shard.leader.before = func() error {
				clock.Add(int64(time.Hour + time.Second)) // past the deadline of the first task
				go func() {
					_, err := shard.db.sweepAbsolute(context.Background(), 10)
					swept <- err
				}()
				select {
				case <-waits:
				case err := <-swept:
					t.Errorf("the sweep did not wait for the delete: %v", err)
					swept <- err
				}
				return outcome
			}
			if err := shard.repo.DeleteTask(context.Background(), "expired"); !errors.Is(err, outcome) {
				t.Fatalf("delete: %v, want %v", err, outcome)
			}
			if err := <-swept; err != nil {
				t.Fatalf("sweep: %v", err)
			}
			requireCounted(t, "after both", shard.db.waiting.tasks, shard.db)
			if got := shard.db.waiting.tasks.Of(absoluteTestTopic, "tenant-a"); got != (WaitingCount{Ready: 1}) {
				t.Fatalf("counted %+v, want the task that is left", got)
			}
		})
	}
}

// TestClaimDropsAnEntryTheSweepRemoved: a batch claim meets the entry of a task
// it cannot take and drops it. The sweep of the deadlines has just removed that
// entry, so the claim removes nothing.
func TestClaimDropsAnEntryTheSweepRemoved(t *testing.T) {
	shard, clock := newLedStore(t)
	ctx := coretask.WithExpiry(context.Background(), time.Unix(0, clock.Load()).Add(time.Hour))
	task, err := shard.repo.Enqueue(ctx, absoluteTestTopic, `{}`, 0, "", 3, "", "", "odd", time.Time{}, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	// A task in progress that has a ready entry all the same.
	task.Status = domain.StatusInProgress
	body, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if err := shard.db.Set(KeyTask(task.ID), body); err != nil {
		t.Fatal(err)
	}

	shard.db.onWrite = func() {
		shard.db.onWrite = nil
		clock.Add(int64(time.Hour + time.Second))
		if n, err := shard.db.sweepAbsolute(context.Background(), 10); n != 1 || err != nil {
			t.Errorf("the sweep retired %d tasks: %v", n, err)
		}
	}
	claimed, err := shard.repo.ClaimMany(context.Background(), countWorker, []domain.Command{absoluteTestTopic}, 60, 5, 50, 3, "tenant-a")
	if len(claimed) != 0 || err != nil {
		t.Fatalf("claimed %v: %v", claimed, err)
	}
	if shard.db.onWrite != nil {
		t.Fatal("the claim dropped nothing")
	}
	requireCounted(t, "after both", shard.db.waiting.tasks, shard.db)
}

// policyReleased is a topic catalog that runs then, once, when a commit of a task
// with a deadline has let go of its locks and whoever made it does not know yet.
type policyReleased struct {
	TopicPolicyReader
	then func()
}

func (r *policyReleased) AcquireAbsolutePolicyRead() func() {
	return func() {
		if then := r.then; then != nil {
			r.then = nil
			then()
		}
	}
}

// TestNoLeaseOfARetiredTask: the sweep of the deadlines takes no stripe. So it can
// retire a task after a claim has committed, or a sweep of the leases has read the
// task, and before either of them puts the lease into the table. It finds no lease
// to drop then, and the task would hold a place until the lease has run out.
func TestNoLeaseOfARetiredTask(t *testing.T) {
	ctx, queue := context.Background(), []domain.Command{absoluteTestTopic}
	claimMany := func(shard *worldShard) error {
		_, err := shard.repo.ClaimMany(ctx, countWorker, queue, 60, 5, 50, 3, "tenant-a")
		return err
	}
	afterCommit := func(shard *worldShard, sweep func()) {
		shard.db.SetTopicPolicyReader(&policyReleased{TopicPolicyReader: worldTopics, then: sweep})
	}
	// atRead lets then happen while somebody who holds the stripe of the task asks
	// for the time, and answers with the time before.
	atRead := func(shard *worldShard, clock func() time.Time, then func()) func() time.Time {
		return func() time.Time {
			now, stripe := clock(), &shard.db.stripes.mu[shard.db.stripes.of("retired")]
			if stripe.TryLock() {
				stripe.Unlock()
			} else if then != nil {
				sweep := then
				then = nil
				sweep()
			}
			return now
		}
	}
	for name, tc := range map[string]struct {
		claimed bool // before
		arm     func(shard *worldShard, sweep func())
		act     func(shard *worldShard) error
	}{
		"a claim": {
			arm: afterCommit,
			act: func(shard *worldShard) error {
				_, _, err := shard.repo.Claim(ctx, countWorker, queue, 60, 50, 3, "tenant-a")
				return err
			},
		},
		"a claim of several": {
			arm: afterCommit,
			act: claimMany,
		},
		"a claim that looks for expired leases": {
			claimed: true,
			arm: func(shard *worldShard, sweep func()) {
				shard.db.Leases.Delete("retired")
				shard.repo.clock = atRead(shard, shard.repo.clock, sweep)
			},
			act: func(shard *worldShard) error {
				return some(shard.repo.requeueExpired(ctx, absoluteTestTopic, 50, 3, "tenant-a"))
			},
		},
		"a sweep of the leases": {
			claimed: true,
			arm: func(shard *worldShard, sweep func()) {
				shard.db.Leases.Set("retired", countWorker, absoluteTestTopic, "tenant-a", 1)
				shard.db.expiryNow = atRead(shard, shard.db.expiryNow, sweep)
			},
			act: func(shard *worldShard) error { return some(shard.reaper.sweepLeases(ctx)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			shard, clock := newLedStore(t)
			lives := time.Hour
			for _, id := range []string{"retired", "kept"} { // in this order, for the claim of one
				deadline := coretask.WithExpiry(ctx, time.Unix(0, clock.Load()).Add(lives))
				if _, err := shard.repo.Enqueue(deadline, absoluteTestTopic, `{}`, 0, "", 3, "", "", id, time.Time{}, "tenant-a"); err != nil {
					t.Fatal(err)
				}
				lives += time.Hour / 2
			}
			if tc.claimed {
				if err := claimMany(shard); err != nil {
					t.Fatal(err)
				}
			}
			swept := 0
			tc.arm(shard, func() {
				clock.Add(int64(time.Hour + time.Second))
				var err error
				if swept, err = shard.db.sweepAbsolute(ctx, 10); err != nil {
					t.Errorf("sweep: %v", err)
				}
			})
			if err := tc.act(shard); err != nil && !errors.Is(err, errNothing) {
				t.Fatal(err)
			}
			if swept != 1 {
				t.Fatalf("the sweep retired %d tasks, want the one that is past its deadline", swept)
			}
			if lease, held := shard.db.Leases.Get("retired"); held {
				t.Errorf("the task is gone and has the lease %+v", lease)
			}
			requireCounted(t, "after both", shard.db.waiting.tasks, shard.db)
		})
	}
}

// TestALateTaskIsInProgressUntilItIsRetired: a claim looks for leases that have run
// out and finds a task that is past its deadline as well. It leaves that one to the
// sweep, in the index as in the lease table.
func TestALateTaskIsInProgressUntilItIsRetired(t *testing.T) {
	ctx := context.Background()
	shard, clock := newLedStore(t)
	deadline := coretask.WithExpiry(ctx, time.Unix(0, clock.Load()).Add(time.Hour))
	if _, err := shard.repo.Enqueue(deadline, absoluteTestTopic, `{}`, 0, "", 3, "", "", "late", time.Time{}, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	for _, claimed := range []bool{true, false} {
		if _, ok, err := shard.repo.Claim(ctx, countWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, "tenant-a"); err != nil || ok != claimed {
			t.Fatalf("claim: %v, %v; want %v", ok, err, claimed)
		}
		requireCounted(t, fmt.Sprintf("claimed: %v", claimed), shard.db.waiting.tasks, shard.db)
		clock.Add(int64(time.Hour + time.Second))
	}
	if _, held := shard.db.Leases.Get("late"); !held {
		t.Fatal("the sweep of the leases will not find the task")
	}
	if n, err := shard.reaper.sweepLeases(ctx); err != nil || n != 1 {
		t.Fatalf("the sweep moved %d tasks, %v; want the late one", n, err)
	}
	if n := shard.db.Leases.Len(); n != 0 {
		t.Fatalf("%d leases are left", n)
	}
	requireCounted(t, "after the sweep", shard.db.waiting.tasks, shard.db)
}

// TestRecountWaitsForACommitOnItsWay: a create of an earlier leadership is still
// on its way when the index is counted for the next one. The store has the task
// already, and its create has yet to count it.
func TestRecountWaitsForACommitOnItsWay(t *testing.T) {
	shard, _ := newLedStore(t)
	rebuilt := make(chan error, 1)
	shard.leader.after = func() {
		shard.leader.epoch.Add(1)
		go func() { rebuilt <- shard.repo.ensureLeaderDispatch(context.Background()) }()
		wait.Until(t, wait.DefaultTimeout, "the count of the new leadership to wait", func() bool {
			if shard.db.waiting.commits.TryRLock() {
				shard.db.waiting.commits.RUnlock()
				return false
			}
			return true
		})
	}
	if _, err := shard.repo.Enqueue(context.Background(), "late", `{}`, 0, "", 3, "", "", "", time.Time{}, countTenant); err != nil {
		t.Fatal(err)
	}
	if err := <-rebuilt; err != nil {
		t.Fatal(err)
	}
	requireCounted(t, "after the change of leadership", shard.db.waiting.tasks, shard.db)
}

// TestCreateOverAnEntryThatIsThere: the key of a delayed entry is the second and
// the ID of the task, so an entry that is there already can be the very one that a
// create adds. In a batch the entries of the other tasks can be new.
func TestCreateOverAnEntryThatIsThere(t *testing.T) {
	for name, quota := range map[string]int64{"no quota": 0, "a quota": 10} {
		for way, create := range map[string]func(*TaskRepository, []coretask.Create) []coretask.Created{
			"one by one": func(repo *TaskRepository, creates []coretask.Create) []coretask.Created {
				return enqueueEach(repo, creates)
			},
			"in a batch": (*TaskRepository).EnqueueMany,
		} {
			t.Run(name+", "+way, func(t *testing.T) {
				w := newWaitingWorld(t, 1, false, quota)
				shard, at := &w.shards[0], w.now().Add(time.Hour)
				if err := shard.db.Set(KeyDelayed("first", countTenant, unixSeconds(at), "task"), nil); err != nil {
					t.Fatal(err)
				}
				creates := plainCreates("first", 2)
				creates[1].TaskID, creates[1].RunAt = "task", at
				mustCreateAll(t, create(shard.repo, creates))
				requireCounted(t, "after the creates", w.waiting, w.dbs()...)
				if got := w.waiting.Of("first", countTenant); got != (WaitingCount{Ready: 1, Delayed: 1}) {
					t.Fatalf("counted %+v, want the two tasks", got)
				}
			})
		}
	}
}

// TestRecountWaitsForACommitThatNobodyCounts: a worker reports a failure to a new
// leader, and the dead letter gets a copy in another queue. A result needs the
// barrier of the leadership and not its numbers, so the index can be counted
// while the commit is on its way. Nobody else will count the copy.
func TestRecountWaitsForACommitThatNobodyCounts(t *testing.T) {
	shard, _ := newLedStore(t)
	ctx, results := context.Background(), NewResultRepository(shard.db, time.UTC)
	if _, err := shard.repo.Enqueue(ctx, "first", `{}`, 0, "", 3, "", "", "", time.Time{}, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	task, _, err := shard.repo.Claim(ctx, countWorker, []domain.Command{"first"}, 60, 50, 3, "tenant-a")
	if err != nil || task == nil {
		t.Fatalf("claim: %v, %v", task, err)
	}
	shard.leader.lose(t, shard.db)
	shard.leader.epoch.Add(1)
	shard.leader.follower.Store(false)

	rebuilt := make(chan error, 1)
	shard.leader.before = func() error {
		go func() { rebuilt <- shard.repo.ensureLeaderDispatch(ctx) }()
		wait.Until(t, wait.DefaultTimeout, "the count to wait or to be done", func() bool {
			if len(rebuilt) > 0 || !shard.db.waiting.commits.TryRLock() {
				return true
			}
			shard.db.waiting.commits.RUnlock()
			return false
		})
		return nil
	}
	if _, err := results.Finish(ctx, submissionBy(countWorker, "tenant-a", task.ID, domain.StatusFailed)); err != nil {
		t.Fatal(err)
	}
	if shard.leader.before != nil {
		t.Fatal("the result wrote nothing")
	}
	if err := <-rebuilt; err != nil {
		t.Fatal(err)
	}
	requireCounted(t, "after the result", shard.db.waiting.tasks, shard.db)
	if got := shard.db.waiting.tasks.Of("second", "tenant-a"); got != (WaitingCount{Ready: 1}) {
		t.Fatalf("counted %+v, want the copy", got)
	}
}

// TestPublishOverAnEntryThatIsThere: so it is for the delayed copies of a message.
// One of the two has its entry already.
func TestPublishOverAnEntryThatIsThere(t *testing.T) {
	for name, quota := range map[string]int64{"no quota": 0, "a quota": 10} {
		t.Run(name, func(t *testing.T) {
			f := newFannedWith(t, 1, quota, "audit", "billing")
			m := message("m-1")
			m.VisibleAt = time.Now().Add(time.Hour)
			if err := f.shards[0].Set(KeyDelayed("events:billing", "acme", unixSeconds(m.VisibleAt), "m-1:billing"), nil); err != nil {
				t.Fatal(err)
			}
			f.publish(m)
			f.requireCounted("after the publish")
			for _, queue := range []domain.Command{"events:audit", "events:billing"} {
				if got := f.waiting.Of(queue, "acme"); got != (WaitingCount{Delayed: 1}) {
					t.Errorf("counted %+v in %s, want its one copy", got, queue)
				}
			}
		})
	}
}

// TestLastWriteToAnEntryDecides: a batch may touch one entry several times, and
// may write what is there already or delete what is not.
func TestLastWriteToAnEntryDecides(t *testing.T) {
	f := newCountFixture(t)
	const cmd = domain.Command("odd-batches")
	entry := KeyPending(cmd, countTenant, 3, 77, "one")
	other := KeyDelayed(cmd, countTenant, 88, "two")
	for i, step := range []struct {
		ops  func(b *pebbledb.Batch) error
		want WaitingCount
	}{
		{func(b *pebbledb.Batch) error { return errors.Join(b.Set(entry, nil, nil), b.Delete(entry, nil)) }, WaitingCount{}},
		{func(b *pebbledb.Batch) error { return errors.Join(b.Delete(entry, nil), b.Set(entry, nil, nil)) }, WaitingCount{Ready: 1}},
		{func(b *pebbledb.Batch) error { return errors.Join(b.Set(entry, nil, nil), b.Set(other, nil, nil)) }, WaitingCount{Ready: 1, Delayed: 1}},
		{func(b *pebbledb.Batch) error { return errors.Join(b.Delete(entry, nil), b.Delete(entry, nil)) }, WaitingCount{Delayed: 1}},
		{func(b *pebbledb.Batch) error { return b.Delete(entry, nil) }, WaitingCount{Delayed: 1}},
		{func(b *pebbledb.Batch) error { return b.Delete(other, nil) }, WaitingCount{}},
	} {
		b := f.db.Batch()
		if err := errors.Join(step.ops(b), f.db.CommitBatch(b), b.Close()); err != nil {
			t.Fatal(err)
		}
		if got := f.db.waiting.tasks.Of(cmd, countTenant); got != step.want {
			t.Fatalf("batch %d: counted %+v, want %+v", i, got, step.want)
		}
		requireCounted(t, fmt.Sprintf("batch %d", i), f.db.waiting.tasks, f.db)
	}
	if left := len(f.db.waiting.tasks.queues); left != 0 {
		t.Fatalf("%d empty queues are remembered", left)
	}
}

// TestRangeDeletionOfTheIndexIsRefused: nobody could tell how many tasks it
// removes. Elsewhere it is fine.
func TestRangeDeletionOfTheIndexIsRefused(t *testing.T) {
	f := newCountFixture(t)
	const cmd = domain.Command("no-ranges")
	f.enqueue(t, cmd, 3)
	lower, upper := PrefixPendingAllPrios(cmd, countTenant)
	for name, bounds := range map[string][2][]byte{
		"one queue": {lower, upper}, "everything": {[]byte("a"), []byte("z")},
	} {
		b := f.db.Batch()
		if err := b.DeleteRange(bounds[0], bounds[1], nil); err != nil {
			t.Fatal(err)
		}
		if err := f.db.CommitBatch(b); !errors.Is(err, errUncountable) {
			t.Fatalf("%s: %v, want %v", name, err, errUncountable)
		}
		_ = b.Close()
	}
	b := f.db.Batch()
	defer b.Close()
	if err := errors.Join(b.DeleteRange([]byte("codeq/other/"), []byte("codeq/other0"), nil), f.db.CommitBatch(b)); err != nil {
		t.Fatalf("a range outside the index: %v", err)
	}
	requireCounted(t, "after the refusals", f.db.waiting.tasks, f.db)
	if f.claim(t, cmd) == nil {
		t.Fatal("the task is gone")
	}
}

// TestNumbersOfAQueue: what others see of the count.
func TestNumbersOfAQueue(t *testing.T) {
	f := newCountFixture(t)
	later := time.Now().Add(time.Hour)
	for _, task := range []struct {
		cmd    domain.Command
		tenant string
		at     time.Time
	}{
		{"Print", "tenant-a", time.Time{}},
		{"PRINT", "tenant-a", later},
		{"print", "tenant-a", later},
		{"print", "tenant-b", time.Time{}},
		{"print", "", later},
		{"scan", "tenant-a", time.Time{}},
	} {
		if _, err := f.repo.Enqueue(context.Background(), task.cmd, `{}`, 0, "", 3, "", "", "", task.at, task.tenant); err != nil {
			t.Fatal(err)
		}
	}
	waiting := f.db.waiting.tasks
	want := map[queueRef]WaitingCount{
		refOf("print", "tenant-a"): {Ready: 1, Delayed: 2}, refOf("print", "tenant-b"): {Ready: 1}, refOf("print", ""): {Delayed: 1}, refOf("scan", "tenant-a"): {Ready: 1},
	}
	if got := f.db.waiting.queues(); !maps.Equal(got, want) {
		t.Fatalf("queues: %+v, want %+v", got, want)
	}
	if got := waiting.Of("pRiNt", "tenant-a"); got != want[refOf("print", "tenant-a")] || got.Total() != 3 {
		t.Fatalf("Of: %+v, %d in all", got, got.Total())
	}
	if got := waiting.Of("print", "tenant-c"); got != (WaitingCount{}) {
		t.Fatalf("a queue nobody used: %+v", got)
	}
}

// ---------------- leadership ----------------

// TestOnlyTheLeaderCountsWaitingTasks: a node has no numbers for a shard that
// another node leads. The next leader has the right ones as soon as it answers,
// and one that loses the leadership forgets them.
func TestOnlyTheLeaderCountsWaitingTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	voters := openRaftVoters(t, ctx, 3)
	old, others := raftLeader(t, voters)
	numbers := func(v *raftVoter) WaitingCount { return v.db.waiting.tasks.Of(gateCommand, gateTenant) }
	later := time.Now().Add(time.Hour)
	for i := range 5 {
		old.create(t, fmt.Sprintf("ready-%d", i))
		if _, err := old.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, "", "", fmt.Sprintf("later-%d", i), later, gateTenant); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.tasks.DeleteTask(ctx, "later-3"); err != nil {
		t.Fatal(err)
	}
	if got := numbers(old); got != (WaitingCount{Ready: 5, Delayed: 4}) {
		t.Fatalf("the leader counts %+v", got)
	}
	for _, v := range others {
		if got := v.db.waiting.queues(); len(got) != 0 {
			t.Fatalf("%s does not lead and counts %+v", v.id, got)
		}
	}

	old.close()
	next, _ := raftLeader(t, voters)
	next.create(t, "ready-5")
	if got := numbers(next); got != (WaitingCount{Ready: 6, Delayed: 4}) {
		t.Fatalf("the next leader counts %+v", got)
	}
	requireCounted(t, "after the change of leader", next.db.waiting.tasks, next.db)
}

// TestCountFollowsTheLeadershipOfEachShard: the shards of a node may have
// different leaders. What it counts is what it leads.
func TestCountFollowsTheLeadershipOfEachShard(t *testing.T) {
	db, led := openTestDB(t), openTestDB(t)
	create := func(repo *TaskRepository) {
		if _, err := repo.Enqueue(context.Background(), "Shared", `{}`, 0, "", 3, "", "", "", time.Time{}, countTenant); err != nil {
			t.Fatal(err)
		}
	}
	create(NewTaskRepository(db, time.UTC, "fixed", 1, 5))
	create(NewTaskRepository(led, time.UTC, "fixed", 1, 5))

	repl := &electedReplicator{barrierReplicator: &barrierReplicator{
		ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()},
		leadershipFeed:              newLeadershipFeed(t),
	}}
	repl.follower.Store(true)
	db.AttachReplicator(repl)
	waiting := NewWaitingTasks(limits.Limits{})
	db.CountWaitingIn(waiting)
	led.CountWaitingIn(waiting)
	repos := []*TaskRepository{NewTaskRepository(db, time.UTC, "fixed", 1, 5), NewTaskRepository(led, time.UTC, "fixed", 1, 5)}
	requireCounted(t, "started again as a follower of one shard", waiting, led)

	repl.epoch.Store(1)
	repl.follower.Store(false)
	for _, repo := range repos {
		create(repo)
	}
	requireCounted(t, "as the leader of both", waiting, db, led)

	repl.lose(t, db)
	requireCounted(t, "without the lost shard", waiting, led)

	repl.epoch.Add(1)
	repl.follower.Store(false)
	if err := repos[0].EnsureLeaderDispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireCounted(t, "with the shard won back", waiting, db, led)
}
