package pebble

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// policyBook is a topic catalog: the policy of each topic, in every tenant.
type policyBook struct {
	mu       sync.Mutex
	policies map[string]queuetopic.Policy
	err      error
}

func (b *policyBook) Get(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return queuetopic.Topic{}, b.err
	}
	policy, found := b.policies[name]
	if !found {
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: queuetopic.PhysicalID(tenant, name)}
	}
	return queuetopic.Topic{TopicID: queuetopic.PhysicalID(tenant, name), TenantID: tenant, TopicName: name, Policy: policy}, nil
}

func (b *policyBook) set(name string, policy queuetopic.Policy) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.policies[name] = policy
}

// withPolicy gives one queue of the stores a policy.
func withPolicy(name string, policy queuetopic.Policy, dbs ...*DB) *policyBook {
	book := &policyBook{policies: map[string]queuetopic.Policy{name: policy}}
	for _, db := range dbs {
		db.SetTopicPolicyReader(book)
	}
	return book
}

// metricOf reads the gauge or counter called name for one command.
func metricOf(t *testing.T, name string, command domain.Command) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "command" && l.GetValue() == string(command) {
					return m.GetGauge().GetValue() + m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// requireInFlight checks what the statistics of a queue say about its workers.
func requireInFlight(t *testing.T, repo repository.TaskRepository, cmd domain.Command, tenant string, want domain.DispatchStats) {
	t.Helper()
	stats, err := repo.QueueStats(context.Background(), cmd, tenant)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if !reflect.DeepEqual(stats.DispatchStats, &want) {
		t.Fatalf("statistics of %s: %+v, want %+v", cmd, stats.DispatchStats, want)
	}
	if stats.InProgress != int64(want.InFlight) {
		t.Fatalf("%d tasks of %s are in progress and %d count as in flight", stats.InProgress, cmd, want.InFlight)
	}
}

// bothClaims are the two ways to take a task. A batch returns its first.
var bothClaims = map[string]func(*countFixture, *testing.T, domain.Command) *domain.Task{
	"claim":       (*countFixture).claim,
	"batch claim": (*countFixture).claimMany,
}

// More ways in which a delivery ends.
var (
	takeBackIt = change{"a claim that is taken back", func(f *changeFixture, task changed) error {
		held, err := f.repo.Get(context.Background(), task.id)
		if err != nil {
			return err
		}
		_, err = f.repo.Release(context.Background(), held, coretask.Limits{MaxAttempts: 3})
		return err
	}}
	lastNackIt = change{"the last nack", func(f *changeFixture, task changed) error {
		_, err := f.repo.Nack(context.Background(), task.id, countWorker, countTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{MaxAttempts: 3})
		return err
	}}
)

// expired is end after the lease of the task has run out.
func expired(end change) change {
	return change{end.name, func(f *changeFixture, task changed) error {
		f.runs++ // the time of the fixture moves on for good
		f.skew += 2 * time.Minute
		return end.run(f, task)
	}}
}

// With a cap of three, the fourth claim finds nothing until one of the three
// tasks is settled, in whichever way, and is woken by it.
func TestCapHoldsUntilALeaseEnds(t *testing.T) {
	t.Parallel()
	// Somebody has asked to cancel the task before its delivery ends. The request
	// alone makes no room, because the worker still has the task.
	cancelled := func(end change) change {
		return change{end.name + " after a cancel", func(f *changeFixture, task changed) error {
			if err := cancelIt.run(f, task); err != nil {
				return err
			}
			if places := f.db.Leases.inFlight.usage(refOf(task.cmd, countTenant)).places; places != 3 {
				return fmt.Errorf("%d tasks are in flight after the cancel, want 3", places)
			}
			return end.run(f, task)
		}}
	}
	for _, end := range []change{
		completeIt, failIt, batchIt, nackIt, nackLater, lastNackIt, deferIt, takeBackIt, expired(sweepIt), expired(repairIt),
		cancelled(stopIt), cancelled(nackIt), cancelled(deferIt), cancelled(takeBackIt), cancelled(expired(sweepIt)), cancelled(expired(repairIt)),
	} {
		for name, claim := range bothClaims {
			t.Run(end.name+", "+name, func(t *testing.T) {
				t.Parallel()
				const cmd = domain.Command("capped")
				f := newChangeFixture(t)
				f.repo.reconcile.interval = time.Hour // only end ends a lease
				withPolicy(string(cmd), queuetopic.Policy{MaxConsumers: 3}, f.db)
				for range 5 {
					f.enqueue(t, cmd, 3)
				}
				var held []*domain.Task
				for range 3 {
					held = append(held, f.claim(t, cmd))
				}
				waiting := f.repo.ClaimWaiter([]domain.Command{cmd}, countTenant).(*claimWaiter)
				if task := claim(f.countFixture, t, cmd); task != nil {
					t.Fatalf("took %s over the cap", task.ID)
				}
				if !waiting.sleep() {
					t.Fatal("the claim that was turned away does not sleep")
				}
				requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 3, MaxInFlight: 3})
				if err := end.run(f, changed{id: held[1].ID, cmd: cmd}); err != nil {
					t.Fatalf("%s: %v", end.name, err)
				}
				if !waiting.woken() {
					t.Fatal("the end of a lease did not wake the claim")
				}
				closeAll([]*claimWaiter{waiting})
				if claim(f.countFixture, t, cmd) == nil {
					t.Fatal("there is room and the claim found nothing")
				}
				if task := claim(f.countFixture, t, cmd); task != nil {
					t.Fatalf("took %s over the cap", task.ID)
				}
				requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 3, MaxInFlight: 3})
			})
		}
	}
}

// A batch takes what the cap leaves, and the queue is the same however a claim
// spells it.
func TestCapBoundsABatch(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("capped")
	f := newChangeFixture(t)
	withPolicy(string(cmd), queuetopic.Policy{MaxConsumers: 3}, f.db)
	for range 5 {
		f.enqueue(t, "CAPPED", 3)
	}
	ctx := context.Background()
	f.claim(t, cmd)
	tasks, err := f.repo.ClaimMany(ctx, countWorker, []domain.Command{"Capped"}, 60, 10, 50, 3, countTenant)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("a batch took %d tasks (%v) and the cap left room for 2", len(tasks), err)
	}
	for _, spelling := range []domain.Command{"capped", "Capped", "CAPPED"} {
		if task := f.claim(t, spelling); task != nil {
			t.Fatalf("a claim of %s took a task over the cap", spelling)
		}
	}
	requireInFlight(t, f.repo, "cAPPED", countTenant, domain.DispatchStats{InFlight: 3, MaxInFlight: 3})
}

// The cap of a tenant bounds all its queues together and no other tenant. The
// end of a task in one queue wakes the claims that were turned away in others.
func TestTenantCapBoundsAllItsQueues(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	db.ShareInFlight(NewInFlight(2))
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.claimFallback = time.Hour
	for range 3 {
		waitEnqueue(t, repo, waitCmd, time.Time{})
		waitEnqueue(t, repo, waitOtherCmd, time.Time{})
	}
	first, _ := waitClaim(t, repo, waitCmd)
	if _, ok := waitClaim(t, repo, waitOtherCmd); !ok || first == nil {
		t.Fatal("setup: the tenant is under its cap")
	}
	other := awake(t, repo, waitOtherCmd)
	both := awake(t, repo, waitCmd, waitOtherCmd)
	for range 2 {
		if task, ok := waitClaim(t, repo, waitCmd, waitOtherCmd); ok {
			t.Fatalf("took %s of %s over the cap of the tenant", task.ID, task.Command)
		}
	}
	if !other.sleep() || !both.sleep() {
		t.Fatal("a claim that was turned away does not sleep")
	}
	of := 2
	requireInFlight(t, repo, waitCmd, waitTenant, domain.DispatchStats{InFlight: 1, TenantInFlight: &of, TenantMaxInFlight: 2})

	if _, _, err := repo.Claim(context.Background(), waitWorker, []domain.Command{waitCmd}, 60, 50, 5, "tenant-b"); err != nil {
		t.Fatal(err)
	}
	if err := tryNack(repo, first.ID, 3600); err != nil {
		t.Fatal(err)
	}
	if !other.woken() || !both.woken() {
		t.Fatal("the end of a task of the tenant left a queue asleep")
	}
	closeAll([]*claimWaiter{other, both})
	requireNobodyWaits(t, repo)
}

// The caps follow the lease table, so they hold after a restart, and a node
// counts only while it leads.
func TestCapSurvivesRestartAndChangeOfLeader(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("cap-survives") // the metric is of the whole process
	policy := queuetopic.Policy{MaxConsumers: 2}
	take := func(t *testing.T, repo *TaskRepository, want int) {
		t.Helper()
		for i := range want + 1 {
			if _, ok := waitClaim(t, repo, cmd); ok != (i < want) {
				t.Fatalf("claim %d of %d: took a task: %v", i+1, want+1, ok)
			}
		}
	}
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		open := func() (*DB, *TaskRepository) {
			db, err := Open(Options{Path: dir})
			if err != nil {
				t.Fatal(err)
			}
			withPolicy(string(cmd), policy, db)
			return db, NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		}
		db, repo := open()
		for range 4 {
			waitEnqueue(t, repo, cmd, time.Time{})
		}
		if _, ok := waitClaim(t, repo, cmd); !ok {
			t.Fatal("setup: nothing to claim")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, repo = open()
		t.Cleanup(func() { _ = db.Close() })
		take(t, repo, 1)
		requireInFlight(t, repo, cmd, waitTenant, domain.DispatchStats{InFlight: 2, MaxInFlight: 2})
	})
	t.Run("change of leader", func(t *testing.T) {
		t.Parallel()
		db := openTestDB(t)
		repl := &electedReplicator{barrierReplicator: &barrierReplicator{
			ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()},
			leadershipFeed:              newLeadershipFeed(t),
		}}
		repl.epoch.Store(1)
		db.AttachReplicator(repl)
		withPolicy(string(cmd), policy, db)
		repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		for range 4 {
			waitEnqueue(t, repo, cmd, time.Time{})
		}
		take(t, repo, 2)
		counted := func() int { return db.Leases.inFlight.usage(refOf(cmd, waitTenant)).places }
		if counted() != 2 {
			t.Fatalf("the leader counts %d tasks in flight, want 2", counted())
		}

		repl.follower.Store(true)
		repl.observe <- false
		wait.Until(t, wait.DefaultTimeout, "the follower to stop counting", func() bool { return !db.Leases.counting() })
		stats, err := repo.QueueStats(context.Background(), cmd, waitTenant)
		if err != nil || stats.DispatchStats != nil || stats.InProgress != 2 || counted() != 0 {
			t.Fatalf("a follower answers %+v %+v, %v and counts %d", stats, stats.DispatchStats, err, counted())
		}
		// A lease the old leadership granted late does not count here.
		db.Leases.Set("late", waitWorker, cmd, waitTenant, 1)
		if counted() != 0 {
			t.Fatal("a follower counts a lease")
		}

		repl.epoch.Add(1)
		repl.follower.Store(false)
		take(t, repo, 0)
		requireInFlight(t, repo, cmd, waitTenant, domain.DispatchStats{InFlight: 2, MaxInFlight: 2})
	})
}

// The shards of one server share the counts.
func TestCapHoldsAcrossShards(t *testing.T) {
	t.Parallel()
	const shards, limit = 3, 4
	shared := NewInFlight(0)
	repos := make([]*TaskRepository, shards)
	for i := range repos {
		db := openTestDB(t)
		db.ShareInFlight(shared)
		withPolicy(string(waitCmd), queuetopic.Policy{MaxConsumers: limit}, db)
		repos[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		repos[i].claimFallback = time.Hour
	}
	sharded := mustShardedTasks(repos)
	for range 12 {
		waitEnqueue(t, sharded, waitCmd, time.Time{})
	}
	waiting := awake(t, sharded, waitCmd)
	tasks, err := sharded.ClaimMany(context.Background(), waitWorker, []domain.Command{waitCmd}, 60, 10, 50, 5, waitTenant)
	if err != nil || len(tasks) != limit {
		t.Fatalf("took %d tasks (%v) with a cap of %d", len(tasks), err, limit)
	}
	if !waiting.sleep() {
		t.Fatal("the claim that was turned away does not sleep")
	}
	requireInFlight(t, sharded, waitCmd, waitTenant, domain.DispatchStats{InFlight: limit, MaxInFlight: limit})
	if err := tryNack(sharded, tasks[0].ID, 3600); err != nil {
		t.Fatal(err)
	}
	if !waiting.woken() {
		t.Fatal("the end of a lease did not wake the claim")
	}
	closeAll([]*claimWaiter{waiting})
}

// A lease that ends in one shard makes room for the tasks of the others. If the
// claim it wakes goes away without looking, the next claim is woken for them,
// although the shard of the lease has nothing to offer.
func TestWakeUpForRoomIsPassedOnAcrossShards(t *testing.T) {
	t.Parallel()
	shared := NewInFlight(0)
	repos := make([]*TaskRepository, 2)
	for i := range repos {
		db := openTestDB(t)
		db.ShareInFlight(shared)
		withPolicy(string(waitCmd), queuetopic.Policy{MaxConsumers: 1}, db)
		repos[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		repos[i].claimFallback = time.Hour
	}
	sharded := mustShardedTasks(repos)
	waitEnqueue(t, repos[0], waitCmd, time.Time{})
	held, ok := waitClaim(t, repos[0], waitCmd)
	if !ok {
		t.Fatal("setup: nothing to claim")
	}
	waitEnqueue(t, repos[1], waitCmd, time.Time{})
	gone, next := awake(t, sharded, waitCmd), awake(t, sharded, waitCmd)
	if task, ok := waitClaim(t, sharded, waitCmd); ok {
		t.Fatalf("took %s over the cap", task.ID)
	}
	if !gone.sleep() || !next.sleep() {
		t.Fatal("setup: a claim does not sleep")
	}
	if err := tryNack(repos[0], held.ID, 3600); err != nil {
		t.Fatal(err)
	}
	if !gone.woken() {
		t.Fatal("the end of the lease woke nobody")
	}
	closeAll([]*claimWaiter{gone})
	if !next.woken() {
		t.Fatal("there is room and a task, and the claim that is left sleeps")
	}
	if _, ok := waitClaim(t, sharded, waitCmd); !ok {
		t.Fatal("the woken claim finds nothing")
	}
	closeAll([]*claimWaiter{next})
	requireNobodyWaits(t, repos...)
}

// A hint that leads to no task keeps no place: not from this claim, which goes
// on to the next hint, and not from the next one.
func TestStaleHintsKeepNoPlace(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("capped")
	for name, claim := range bothClaims {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newChangeFixture(t)
			withPolicy(string(cmd), queuetopic.Policy{MaxConsumers: 2}, f.db)
			for range 3 {
				gone := f.enqueue(t, cmd, 3)
				if err := f.db.Delete(KeyTask(gone.ID)); err != nil {
					t.Fatal(err)
				}
			}
			live := f.enqueue(t, cmd, 3)
			var got *domain.Task
			for range 3 {
				if got = claim(f.countFixture, t, cmd); got != nil {
					break
				}
			}
			if got == nil || got.ID != live.ID {
				t.Fatalf("claimed %+v, want %s", got, live.ID)
			}
			requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 1, MaxInFlight: 2})
		})
	}
}

// A batch that fills the cap with hints of deleted tasks finds out only when it
// has all of them in hand. It then goes on to the tasks behind them, however
// many more it was asked for.
func TestBatchGoesPastDeletedTasksUnderACap(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("capped")
	f := newCountFixture(t)
	withPolicy(string(cmd), queuetopic.Policy{MaxConsumers: 2}, f.db)
	for i := range 5 {
		id := fmt.Sprintf("deleted-%d", i)
		f.createNamed(t, id, cmd, 0, time.Time{})
		f.remove(t, id)
	}
	var want, got []string
	for range 3 {
		want = append(want, f.enqueue(t, cmd, 3).ID)
	}
	tasks, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{cmd}, 60, 10, 50, 3, countTenant)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		got = append(got, task.ID)
	}
	if !slices.Equal(got, want[:2]) {
		t.Fatalf("one batch claimed %v, want the first two of %v", got, want)
	}
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 2, MaxInFlight: 2})
}

// An expired head that a claim holds until it retires leaves the place to the
// task behind it.
func TestExpiredHeadLeavesItsPlace(t *testing.T) {
	db, repo, _, clock := absoluteFixture(t)
	db.policyReader = cappedPolicies{TopicPolicyReader: db.policyReader, limit: 1}
	enqueueAbsolute(t, repo, clock, "old-1", "", time.Time{}, 5) // each has an hour
	enqueueAbsolute(t, repo, clock, "old-2", "", time.Time{}, 5)
	clock.Add(int64(40 * time.Minute))
	enqueueAbsolute(t, repo, clock, "fresh", "", time.Time{}, 5)
	clock.Add(int64(40 * time.Minute))
	task, ok, err := repo.Claim(context.Background(), "w", []domain.Command{absoluteTestTopic}, 60, 50, 5, "tenant-a")
	if err != nil || !ok || task.ID != "fresh" {
		t.Fatalf("claimed %+v (%v, %v), want the live task behind the expired ones", task, ok, err)
	}
	requireInFlight(t, repo, absoluteTestTopic, "tenant-a", domain.DispatchStats{InFlight: 1, MaxInFlight: 1})
}

// cappedPolicies adds a cap to every topic.
type cappedPolicies struct {
	TopicPolicyReader
	limit int
}

func (p cappedPolicies) Get(ctx context.Context, tenant, name string) (queuetopic.Topic, error) {
	topic, err := p.TopicPolicyReader.Get(ctx, tenant, name)
	topic.Policy.MaxConsumers = p.limit
	return topic, err
}

// While the switch is off, or without a policy, nothing is capped. The tasks
// count nevertheless, so the caps are right from the moment they apply.
func TestCapsApplyOnceTheyAreSwitchedOn(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("capped")
	f := newChangeFixture(t)
	f.db.ShareInFlight(NewInFlight(4))
	book := withPolicy(string(cmd), queuetopic.Policy{MaxConsumers: 2}, f.db)
	var on atomic.Bool
	f.db.SetDispatchLimits(on.Load)
	for range 9 {
		f.enqueue(t, cmd, 3)
	}
	var held []*domain.Task
	for range 5 {
		task := f.claim(t, cmd)
		if task == nil {
			t.Fatal("a cap applied although the switch is off")
		}
		held = append(held, task)
	}
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 5})
	on.Store(true)
	for i, task := range held {
		if task := f.claim(t, cmd); task != nil {
			t.Fatalf("took a task over the cap with %d in flight", len(held)-i)
		}
		if err := completeIt.run(f, changed{id: task.ID}); err != nil {
			t.Fatal(err)
		}
		if i == 3 {
			break // one is left, and the queue may have two
		}
	}
	if f.claim(t, cmd) == nil || f.claim(t, cmd) != nil {
		t.Fatal("a cap of 2 with one task in flight has room for one more")
	}

	// A policy that changes applies to the next claim, and one that cannot be
	// read fails it: nobody knows what it protects.
	book.set(string(cmd), queuetopic.Policy{MaxConsumers: 3})
	if f.claim(t, cmd) == nil || f.claim(t, cmd) != nil {
		t.Fatal("a cap raised to 3 has room for one more")
	}
	broken := errors.New("the catalog cannot be read")
	book.err = broken
	if _, _, err := f.repo.Claim(context.Background(), countWorker, []domain.Command{cmd}, 60, 50, 3, countTenant); !errors.Is(err, broken) {
		t.Fatalf("claim: %v, want the error of the catalog", err)
	}
	if _, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{cmd}, 60, 5, 50, 3, countTenant); !errors.Is(err, broken) {
		t.Fatalf("batch claim: %v, want the error of the catalog", err)
	}
}

// A result commits next to a rebuild, which had read the task before. Its lease
// must not come back: it would hold a place, and room in its concurrency key,
// until it would have run out.
func TestLeaseThatEndsDuringARebuildStaysAway(t *testing.T) {
	t.Parallel()
	table := newLeaseTable()
	key := keyRef{queue: refOf(waitCmd, waitTenant), name: "k"}
	lease := func(id string) *domain.Task {
		return &domain.Task{ID: id, Command: waitCmd, TenantID: waitTenant, WorkerID: "w", ConcurrencyKey: key.name}
	}
	expect := func(want int, why string) {
		t.Helper()
		places, room := table.inFlight.usage(key.queue).places, 0
		if load := table.keys.loads[key]; load != nil {
			room = load.running
		}
		if table.Len() != want || places != want || room != want {
			t.Fatalf("%d leases with %d places and room for %d in their key, want %d of each: %s", table.Len(), places, room, want, why)
		}
	}

	over := table.recovering()
	table.recover(lease("stays"), 1)
	table.Delete("ends") // the scan has read it and not yet recovered it
	table.recover(lease("ends"), 1)
	table.Delete("again")
	table.restore(lease("again"), 1) // claimed once more by a claim under way
	table.recover(lease("again"), 1)
	over()
	if _, held := table.Get("ends"); held {
		t.Fatal("the lease that ended is back")
	}
	expect(2, "two did not end")
	table.Delete("stays")
	expect(1, "one more ended")
	table.recover(lease("stays"), 1)
	expect(2, "what ended before a scan began must not hide what the scan finds")
	table.Clear()
	expect(0, "the table was cleared")
}

// The metric follows the places, over every tenant of a command and through the
// loss of the leadership.
func TestInFlightIsReported(t *testing.T) {
	t.Parallel()
	const cmd, name = domain.Command("cap-reported"), "codeq_queue_inflight"
	table := newLeaseTable()
	table.Set("a", waitWorker, cmd, waitTenant, 1)
	table.Set("b", waitWorker, cmd, "tenant-b", 1)
	table.Set("b", waitWorker, cmd, "tenant-b", 2) // the same task, claimed again
	table.Set("c", waitWorker, "cap-reported-elsewhere", waitTenant, 1)
	if got := metricOf(t, name, cmd); got != 2 {
		t.Fatalf("%s is %v with two leases", name, got)
	}
	table.Delete("a")
	table.Delete("a")
	if got := metricOf(t, name, cmd); got != 1 {
		t.Fatalf("%s is %v with one lease", name, got)
	}
	table.setCounting(false)
	if got := metricOf(t, name, cmd); got != 0 || table.Len() != 2 {
		t.Fatalf("%s is %v on a node that does not lead, with %d leases in its table", name, got, table.Len())
	}
}

// The counters of idle queues go when many have come up, and those in use stay.
func TestInFlightForgetsIdleQueues(t *testing.T) {
	t.Parallel()
	f := NewInFlight(5)
	busy := f.add("busy", refOf("busy", "t0"))
	for i := range 5 * tidyQueues {
		cmd := domain.Command(fmt.Sprintf("queue-%d", i))
		lim := dispatchLimits{queue: refOf(cmd, fmt.Sprintf("t%d", i%7))}
		place, refused := f.take(cmd, lim)
		if refused != notRefused {
			t.Fatalf("a queue without a limit turned a claim away: %v", refused)
		}
		f.giveUp(place)
	}
	if len(f.queues) > tidyQueues || len(f.tenants) > 7 {
		t.Fatalf("%d queues and %d tenants are kept", len(f.queues), len(f.tenants))
	}
	if used := f.usage(refOf("busy", "t0")); used.places != 1 || used.tenantPlaces != 1 || busy.places != 1 {
		t.Fatalf("the busy queue and its tenant: %+v", used)
	}
}

// Tasks are created, claimed alone and in batches, finished and given back,
// while claims come and go, with no fallback tick. The caps are never passed,
// and no claim sleeps in front of a task there is room for.
func TestCapsUnderLoad(t *testing.T) {
	t.Parallel()
	const rounds, queueCap, tenantCap = 60, 2, 3
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			t.Parallel()
			shared := NewInFlight(tenantCap)
			repos := make([]*TaskRepository, shards)
			results := make([]*ResultRepository, shards)
			for i := range repos {
				db := openTestDB(t)
				db.ShareInFlight(shared)
				withPolicy(string(waitCmd), queuetopic.Policy{MaxConsumers: queueCap}, db)
				repos[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5)
				repos[i].claimFallback = time.Hour
				results[i] = NewResultRepository(db, time.UTC)
			}
			repo := mustShardedTasks(repos)
			for round := range rounds {
				cappedRound(t, repo, mustShardedResults(results), round, queueCap, tenantCap)
				requireNobodyWaits(t, repos...)
				for _, cmd := range []domain.Command{waitCmd, waitOtherCmd} {
					if used := shared.usage(refOf(cmd, waitTenant)); used != (queueUsage{}) {
						t.Fatalf("round %d: %+v of %s count after all tasks are done", round, used, cmd)
					}
				}
				if t.Failed() {
					return
				}
			}
		})
	}
}

func cappedRound(t *testing.T, repo *ShardedTaskRepository, results *ShardedResultRepository, round, queueCap, tenantCap int) {
	t.Helper()
	const claims, tasks = 5, 10
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	var capped, all, done atomic.Int64
	run := func(task *domain.Task) {
		of := &all
		if task.Command == waitCmd {
			of = &capped
			if n := capped.Add(1); n > int64(queueCap) {
				t.Errorf("round %d: %d tasks of the queue in flight", round, n)
			}
		}
		if n := all.Add(1); n > int64(tenantCap) {
			t.Errorf("round %d: %d tasks of the tenant in flight", round, n)
		}
		time.Sleep(rand.N(200 * time.Microsecond))
		if of == &capped {
			capped.Add(-1)
		}
		all.Add(-1)
		var err error
		switch rand.IntN(5) {
		case 0:
			err = tryNack(repo, task.ID, 0)
		case 1:
			err = tryAbandon(repo, task.ID)
		default:
			if _, err = results.Finish(context.Background(), submissionBy(waitWorker, waitTenant, task.ID, domain.StatusCompleted)); err == nil && done.Add(1) == tasks {
				cancel()
			}
		}
		if err != nil {
			t.Errorf("round %d: settle: %v", round, err)
		}
	}
	take := func(ctx context.Context) {
		commands := []domain.Command{waitCmd, waitOtherCmd}
		rand.Shuffle(2, func(a, b int) { commands[a], commands[b] = commands[b], commands[a] })
		got, err := batchWaiting(ctx, repo, 1+rand.IntN(3), commands...)
		if err != nil && ctx.Err() == nil {
			t.Errorf("round %d: claim: %v", round, err)
		}
		for _, task := range got {
			run(task)
		}
	}
	var wg sync.WaitGroup
	for range claims {
		wg.Go(func() {
			for ctx.Err() == nil {
				take(ctx)
			}
		})
	}
	for range claims { // these give up after a moment
		wg.Go(func() {
			short, stop := context.WithTimeout(ctx, rand.N(2*time.Millisecond))
			defer stop()
			take(short)
		})
	}
	for range tasks {
		wg.Go(func() {
			time.Sleep(rand.N(2 * time.Millisecond))
			cmd := []domain.Command{waitCmd, waitCmd, waitOtherCmd}[rand.IntN(3)]
			if _, err := repo.Enqueue(context.Background(), cmd, `{}`, 0, "", 1000, "", "", "", time.Time{}, waitTenant); err != nil {
				t.Errorf("round %d: enqueue: %v", round, err)
			}
		})
	}
	wg.Wait()
	if done.Load() != tasks {
		t.Fatalf("round %d: %d of %d tasks finished: one is queued, there is room, and every claim sleeps", round, done.Load(), tasks)
	}
}
