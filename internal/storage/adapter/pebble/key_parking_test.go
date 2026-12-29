package pebble

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// keyedTask is a task as a test of the concurrency keys creates it.
type keyedTask struct {
	id       string
	key      string // none when it is empty
	limit    int
	priority int
	delay    time.Duration
}

// inKey are n tasks of one key: a1, a2, a3 for the key a.
func inKey(key string, limit, n int) []keyedTask {
	tasks := make([]keyedTask, n)
	for i := range tasks {
		tasks[i] = keyedTask{id: fmt.Sprint(key, i+1), key: key, limit: limit}
	}
	return tasks
}

func (f *countFixture) createKeyed(t *testing.T, cmd domain.Command, tasks ...keyedTask) {
	t.Helper()
	for _, spec := range tasks {
		var visibleAt time.Time
		if spec.delay > 0 {
			visibleAt = f.repo.now().Add(spec.delay)
		}
		ctx := coretask.WithConcurrency(context.Background(), spec.key, spec.limit)
		task, err := f.repo.Enqueue(ctx, cmd, `{}`, spec.priority, "", 5, "", "", spec.id, visibleAt, countTenant)
		if err != nil || task.ConcurrencyKey != spec.key || task.ConcurrencyLimit != spec.limit {
			t.Fatalf("create %+v: %+v, %v", spec, task, err)
		}
	}
}

// take claims a task and returns its ID, or "" when there is none for it.
func (f *countFixture) take(t *testing.T, cmd domain.Command) string {
	t.Helper()
	if task := f.claim(t, cmd); task != nil {
		return task.ID
	}
	return ""
}

// expectTaken holds one claim after the other to the tasks want. An empty name
// stands for a claim that finds nothing.
func (f *countFixture) expectTaken(t *testing.T, cmd domain.Command, want ...string) {
	t.Helper()
	for i, id := range want {
		if got := f.take(t, cmd); got != id {
			t.Fatalf("claim %d of %d took %q, want %q", i+1, len(want), got, id)
		}
	}
}

// run applies a change to a task and requires that it succeeds.
func (f *changeFixture) run(t *testing.T, c change, cmd domain.Command, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := c.run(f, changed{id: id, cmd: cmd}); err != nil {
			t.Fatalf("%s of %s: %v", c.name, id, err)
		}
	}
}

// expectParked checks how many tasks of a queue run, wait in line and hold their
// key, according to the statistics and the metric.
func (f *countFixture) expectParked(t *testing.T, cmd domain.Command, inFlight, parked, held int) {
	t.Helper()
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: inFlight, Parked: parked, Held: held})
	if got := metricOf(t, "codeq_dispatch_parked", cmd); got != float64(parked) {
		t.Fatalf("codeq_dispatch_parked is %v for %s, want %d", got, cmd, parked)
	}
}

// expectNoKeys requires that nothing is left of the keys once nobody uses them.
func (f *countFixture) expectNoKeys(t *testing.T) {
	t.Helper()
	requireEmptyDispatch(t, f.repo)
	k := &f.db.Leases.keys
	if len(f.repo.lines)+len(f.repo.hintKeys)+len(k.loads)+len(k.tasks)+len(k.held) != 0 {
		t.Fatalf("left behind: lines %v, hints with a key %v, keys %v, tasks %v, holds %v", f.repo.lines, f.repo.hintKeys, k.loads, k.tasks, k.held)
	}
}

var orderedPolicy = queuetopic.Policy{Dispatch: queuetopic.Dispatch{Ordered: true}}

func perKey(limit int) queuetopic.Policy {
	return queuetopic.Policy{Dispatch: queuetopic.Dispatch{MaxInFlightPerKey: limit}}
}

// Two tasks of a key with the limit 2 run and the others wait, while the tasks of
// another key and those without one go past them.
func TestKeyLimitStopsOnlyItsKey(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-limit")
	mixed := slices.Concat(inKey("a", 2, 5), inKey("b", 0, 2), []keyedTask{{id: "none-1"}, {id: "none-2"}})

	t.Run("claim", func(t *testing.T) {
		t.Parallel()
		f := newChangeFixture(t)
		f.createKeyed(t, cmd, mixed...)
		f.expectTaken(t, cmd, "a1", "a2", "b1", "none-1", "none-2", "")
		requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 5, Parked: 4})
		f.run(t, completeIt, cmd, "b1", "none-1", "none-2")
		f.expectTaken(t, cmd, "b2", "")
		f.run(t, completeIt, cmd, "a2")
		f.expectTaken(t, cmd, "a3", "")
		f.run(t, completeIt, cmd, "a1", "a3")
		f.expectTaken(t, cmd, "a4", "a5", "")
		f.run(t, completeIt, cmd, "a4", "a5", "b2")
		f.expectNoKeys(t)
	})
	t.Run("batch claim", func(t *testing.T) {
		t.Parallel()
		f := newChangeFixture(t)
		f.createKeyed(t, "key-limit-batch", mixed...)
		for _, want := range [][]string{{"a1", "a2", "b1", "none-1"}, {"none-2"}, nil} {
			tasks, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{"key-limit-batch"}, 60, 4, 50, 3, countTenant)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, task := range tasks {
				got = append(got, task.ID)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("a batch took %v, want %v", got, want)
			}
		}
		f.expectParked(t, "key-limit-batch", 5, 4, 0)
	})
}

// afterACancel is end once somebody has asked to cancel the task.
func afterACancel(end change) change {
	return change{end.name + " after a cancel", func(f *changeFixture, task changed) error {
		if err := cancelIt.run(f, task); err != nil {
			return err
		}
		return end.run(f, task)
	}}
}

// However the delivery of a task ends, the next one of its key follows at once,
// and a claim that waits is woken for it. On an ordered queue a task that comes
// back goes first, and one that is delayed keeps its key until it is due.
func TestEndOfADeliveryLetsTheNextOfItsKeyGo(t *testing.T) {
	t.Parallel()
	const (
		gone    = "gone"
		back    = "back at once"
		delayed = "delayed"
	)
	ends := []struct {
		change
		becomes string
	}{
		{completeIt, gone},
		{failIt, gone},
		{batchIt, gone},
		{lastNackIt, gone},
		{nackIt, back},
		{deferIt, back},
		{takeBackIt, back},
		{nackLater, delayed},
		{expired(sweepIt), delayed},
		{expired(repairIt), delayed},
		{afterACancel(stopIt), gone},
		{afterACancel(nackIt), gone},
		{afterACancel(nackLater), gone},
		{afterACancel(deferIt), gone},
		{afterACancel(expired(sweepIt)), gone},
		{afterACancel(expired(repairIt)), gone},
	}
	for _, end := range ends {
		for _, ordered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ordered %v", end.name, ordered), func(t *testing.T) {
				t.Parallel()
				const cmd = domain.Command("key-ends")
				f := newChangeFixture(t)
				f.stopTime()
				f.repo.reconcile.interval = time.Hour // only end ends a lease
				withPolicy(string(cmd), queuetopic.Policy{Dispatch: queuetopic.Dispatch{Ordered: ordered}}, f.db)
				f.createKeyed(t, cmd, inKey("a", 0, 3)...)
				f.expectTaken(t, cmd, "a1")
				waiting := f.repo.ClaimWaiter([]domain.Command{cmd}, countTenant).(*claimWaiter)
				f.expectTaken(t, cmd, "")
				if !waiting.sleep() {
					t.Fatal("the claim that found the key full does not sleep")
				}
				f.run(t, end.change, cmd, "a1")

				rest := []string{"a2", "a3"}
				switch {
				case end.becomes == back && ordered:
					rest = []string{"a1", "a2", "a3"}
				case end.becomes != gone && !ordered:
					rest = []string{"a2", "a3", "a1"}
				}
				if holds := end.becomes == delayed && ordered; holds {
					f.expectTaken(t, cmd, "")
					requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{Parked: 2, Held: 1})
					rest = []string{"a1", "a2", "a3"}
				} else if !waiting.woken() {
					t.Fatal("there is a task and the claim that waits for it sleeps")
				}
				closeAll([]*claimWaiter{waiting})
				if end.becomes == delayed {
					f.skew += time.Minute
				}
				for i, id := range rest {
					f.expectTaken(t, cmd, id, "")
					requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 1, Parked: len(rest) - i - 1})
					f.run(t, completeIt, cmd, id)
				}
				f.expectNoKeys(t)
			})
		}
	}
}

// A delayed task of an ordered queue gives up its key when it goes for good,
// whoever takes it away.
func TestHoldEndsWithTheTask(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-hold")
	for _, end := range []change{deleteIt, cancelIt, purgeDelayed} {
		t.Run(end.name, func(t *testing.T) {
			t.Parallel()
			f := newChangeFixture(t)
			withPolicy(string(cmd), orderedPolicy, f.db)
			f.createKeyed(t, cmd, inKey("a", 0, 2)...)
			f.expectTaken(t, cmd, "a1")
			f.run(t, nackLater, cmd, "a1")
			waiting := f.repo.ClaimWaiter([]domain.Command{cmd}, countTenant).(*claimWaiter)
			f.expectTaken(t, cmd, "")
			if !waiting.sleep() {
				t.Fatal("the claim that found the key held does not sleep")
			}
			f.run(t, end, cmd, "a1")
			if !waiting.woken() {
				t.Fatal("the key is free and the claim that waits for it sleeps")
			}
			closeAll([]*claimWaiter{waiting})
			f.expectTaken(t, cmd, "a2")
			f.run(t, completeIt, cmd, "a2")
			f.expectNoKeys(t)
		})
	}
}

// The sweep of the reaper goes through the leases it has listed. When a claim has
// repaired one of them meanwhile, the task is delayed and keeps its key.
func TestLateSweepLeavesAHold(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-late-sweep")
	f := newChangeFixture(t)
	f.stopTime()
	f.repo.reconcile.interval = time.Hour
	withPolicy(string(cmd), orderedPolicy, f.db)
	f.createKeyed(t, cmd, inKey("a", 0, 2)...)
	f.expectTaken(t, cmd, "a1")
	f.run(t, expired(repairIt), cmd, "a1")
	f.run(t, sweepIt, cmd, "a1")
	f.expectTaken(t, cmd, "")
	f.skew += time.Minute
	f.expectTaken(t, cmd, "a1", "")
}

// A parked task that is deleted, cancelled or purged leaves its line at once, and
// the one behind it takes its place.
func TestParkedTaskThatIsTakenAway(t *testing.T) {
	t.Parallel()
	for i, end := range []change{deleteIt, cancelIt, purgeReady} {
		t.Run(end.name, func(t *testing.T) {
			t.Parallel()
			cmd := domain.Command(fmt.Sprint("key-gone-", i))
			f := newChangeFixture(t)
			f.createKeyed(t, cmd, inKey("a", 1, 3)...)
			f.expectTaken(t, cmd, "a1", "")
			f.expectParked(t, cmd, 1, 2, 0)
			if f.run(t, end, cmd, "a2"); end.name == purgeReady.name {
				f.expectParked(t, cmd, 1, 0, 0) // it takes them all
				f.createKeyed(t, cmd, keyedTask{id: "a3", key: "a", limit: 1})
				f.expectTaken(t, cmd, "")
			}
			f.expectParked(t, cmd, 1, 1, 0)
			f.run(t, completeIt, cmd, "a1")
			f.expectTaken(t, cmd, "a3")
			f.expectParked(t, cmd, 1, 0, 0)
			f.run(t, completeIt, cmd, "a3")
			f.expectNoKeys(t)
		})
	}
}

// The first task of a line decides whether it goes on, by its own limit. The
// ones behind it wait, also when their limit would let them start.
func TestTaskIsMeasuredByItsOwnLimit(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-own-limit")
	f := newChangeFixture(t)
	withPolicy(string(cmd), perKey(2), f.db)
	f.createKeyed(t, cmd,
		keyedTask{id: "three-1", key: "k", limit: 3}, keyedTask{id: "one", key: "k", limit: 1},
		keyedTask{id: "three-2", key: "k", limit: 3}, keyedTask{id: "topic-1", key: "k"}, keyedTask{id: "topic-2", key: "k"})
	f.expectTaken(t, cmd, "three-1", "")
	f.run(t, completeIt, cmd, "three-1")
	f.expectTaken(t, cmd, "one", "three-2", "") // the limit of the topic is 2
	f.run(t, completeIt, cmd, "one")
	f.expectTaken(t, cmd, "topic-1", "")
	f.run(t, completeIt, cmd, "topic-1")
	f.expectTaken(t, cmd, "topic-2", "")
}

// The room of a key goes to the highest priority that waits for it, and there to
// the task that was created first. Between the keys that have room it is the
// same, whichever got it first.
func TestRoomGoesByPriorityThenByAge(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-turns")
	f := newChangeFixture(t)
	f.createKeyed(t, cmd,
		keyedTask{id: "a-runs", key: "a"}, keyedTask{id: "b-runs", key: "b"},
		keyedTask{id: "a-low-1", key: "a", priority: 1}, keyedTask{id: "a-low-2", key: "a", priority: 1})
	f.expectTaken(t, cmd, "a-low-1", "b-runs", "")
	f.createKeyed(t, cmd,
		keyedTask{id: "a-high-1", key: "a", priority: 7}, keyedTask{id: "b-high", key: "b", priority: 7}, keyedTask{id: "a-high-2", key: "a", priority: 7})
	f.expectTaken(t, cmd, "")
	f.run(t, completeIt, cmd, "b-runs")
	f.run(t, completeIt, cmd, "a-low-1")
	f.expectTaken(t, cmd, "a-high-1", "b-high", "")
	f.run(t, completeIt, cmd, "a-high-1")
	f.expectTaken(t, cmd, "a-high-2", "")
	f.run(t, completeIt, cmd, "a-high-2")
	f.expectTaken(t, cmd, "a-low-2", "")
	f.run(t, completeIt, cmd, "a-low-2")
	f.expectTaken(t, cmd, "a-runs", "")
}

// A task that was created with a delay holds nothing. On an ordered queue it goes
// before the tasks that were created after it, once it is due, and otherwise
// behind the ones that are ready by then.
func TestDelayedCreateTakesItsPlaceWhenItIsDue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		policy queuetopic.Policy
		rest   []string
	}{
		"ordered":     {orderedPolicy, []string{"late", "a2"}},
		"not ordered": {queuetopic.Policy{}, []string{"a2", "late"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const cmd = domain.Command("key-delayed")
			f := newChangeFixture(t)
			withPolicy(string(cmd), tc.policy, f.db)
			f.createKeyed(t, cmd, keyedTask{id: "late", key: "a", delay: 30 * time.Second})
			f.createKeyed(t, cmd, inKey("a", 0, 2)...)
			f.expectTaken(t, cmd, "a1", "")
			f.skew += 40 * time.Second // the lease of a1 goes on
			f.expectTaken(t, cmd, "")
			f.run(t, completeIt, cmd, "a1")
			for _, id := range tc.rest {
				f.expectTaken(t, cmd, id, "")
				f.run(t, completeIt, cmd, id)
			}
			f.expectNoKeys(t)
		})
	}
}

// The policy counts as it is when a claim looks. Tasks that wait follow a change.
func TestKeysFollowThePolicy(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-policy")
	f := newChangeFixture(t)
	book := withPolicy(string(cmd), queuetopic.Policy{}, f.db)
	f.createKeyed(t, cmd, inKey("a", 0, 6)...)
	f.createKeyed(t, cmd, keyedTask{id: "own", key: "a", limit: 6})
	f.expectTaken(t, cmd, "a1", "")
	book.set(string(cmd), perKey(3))
	f.expectTaken(t, cmd, "a2", "a3", "")
	book.set(string(cmd), perKey(1))
	f.run(t, completeIt, cmd, "a1", "a3")
	f.expectTaken(t, cmd, "")

	// Ordered now: the task that runs comes back before the ones behind it, and
	// holds its key meanwhile. The limit of a task does not count.
	book.set(string(cmd), orderedPolicy)
	f.run(t, nackLater, cmd, "a2")
	f.expectTaken(t, cmd, "")
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{Parked: 4, Held: 1})
	f.skew += time.Minute
	f.expectTaken(t, cmd, "a2", "")

	// Not ordered any more, while a task holds the key: that keeps nobody back.
	f.run(t, nackLater, cmd, "a2")
	book.set(string(cmd), perKey(2))
	f.expectTaken(t, cmd, "a4", "a5", "")
	f.run(t, completeIt, cmd, "a4")
	f.expectTaken(t, cmd, "a6", "own", "") // the last one has a limit of six
	f.skew += 30 * time.Second
	f.expectTaken(t, cmd, "") // a2 is due and goes to the end
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 3, Parked: 1})
	f.run(t, completeIt, cmd, "a5", "a6")
	f.expectTaken(t, cmd, "a2", "")
}

// Whoever deletes, cancels or requeues a task has it in hand for a moment. If it
// is the first of its line nobody passes it, and a claim is woken when it is free.
func TestTaskInOtherHandsKeepsItsPlace(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-in-hand")
	f := newChangeFixture(t)
	withPolicy(string(cmd), orderedPolicy, f.db)
	f.createKeyed(t, cmd, slices.Concat(inKey("a", 0, 2), inKey("b", 0, 1))...)
	if !f.repo.tryReserve("a1") {
		t.Fatal("setup: a1 is taken")
	}
	f.expectTaken(t, cmd, "b1")
	waiting := f.repo.ClaimWaiter([]domain.Command{cmd}, countTenant).(*claimWaiter)
	f.expectTaken(t, cmd, "")
	if !waiting.sleep() {
		t.Fatal("the claim that found the task in other hands does not sleep")
	}
	f.repo.release("a1")
	if !waiting.woken() {
		t.Fatal("the task is free and the claim sleeps")
	}
	closeAll([]*claimWaiter{waiting})
	f.expectTaken(t, cmd, "a1", "")
	f.run(t, completeIt, cmd, "a1")
	f.expectTaken(t, cmd, "a2", "")
}

// A claim whose commit fails gives the task back to its place and leaves the key.
func TestFailedClaimLeavesTheKeyAsItWas(t *testing.T) {
	t.Parallel()
	for name, claim := range hintClaims {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const cmd = domain.Command("key-failed-claim")
			f := newChangeFixture(t)
			repl := &switchReplicator{db: f.db.Raw()}
			f.db.AttachReplicator(repl)
			withPolicy(string(cmd), orderedPolicy, f.db)
			f.createKeyed(t, cmd, slices.Concat(inKey("a", 0, 2), inKey("b", 0, 1))...)
			for range 3 {
				repl.fail.Store(true)
				if tasks, err := claim(context.Background(), f.repo, cmd); err == nil {
					t.Fatalf("setup: the claim succeeded: %v", tasks)
				}
				repl.fail.Store(false)
			}
			f.expectTaken(t, cmd, "a1", "b1", "")
			f.run(t, completeIt, cmd, "a1")
			f.expectTaken(t, cmd, "a2", "")
			f.run(t, completeIt, cmd, "a2", "b1")
			f.expectNoKeys(t)
		})
	}
}

// A limit of the queue that turns a claim away leaves the key as it was, and the
// place that comes free goes to the task that was next.
func TestCapOfTheQueueLeavesTheKeysAlone(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-and-cap")
	f := newChangeFixture(t)
	policy := perKey(2)
	policy.MaxConsumers = 2
	withPolicy(string(cmd), policy, f.db)
	f.createKeyed(t, cmd, slices.Concat(inKey("a", 0, 1), inKey("b", 0, 1), inKey("c", 0, 2))...)
	f.expectTaken(t, cmd, "a1", "b1", "", "")
	f.run(t, completeIt, cmd, "b1")
	f.expectTaken(t, cmd, "c1", "")
	if load := f.db.Leases.keys.loads[keyRef{queue: refOf(cmd, countTenant), name: "c"}]; load.running != 1 {
		t.Fatalf("%d tasks count in the key of one", load.running)
	}
	f.run(t, completeIt, cmd, "a1", "c1")
	f.expectTaken(t, cmd, "c2", "")
	f.run(t, completeIt, cmd, "c2")
	f.expectNoKeys(t)
}

// With more tasks than the hints that fit, the ones of the other keys are found
// behind a long line, the order stays, and the memory keeps its bound.
func TestLongLineIsReadFromTheStore(t *testing.T) {
	t.Parallel()
	for _, hintCap := range []int{1, 2, 3, 8, 40} {
		t.Run(strconv.Itoa(hintCap), func(t *testing.T) {
			t.Parallel()
			const cmd, busy, others = domain.Command("key-overflow"), 60, 12
			f := newChangeFixture(t)
			f.serve(f.db, hintCap, f.repo.clock)
			withPolicy(string(cmd), orderedPolicy, f.db)
			f.createKeyed(t, cmd, inKey("busy", 0, busy)...)
			var late []string
			for i := range others {
				key := []string{"x", "y", ""}[i%3]
				late = append(late, fmt.Sprint("late-", i))
				f.createKeyed(t, cmd, keyedTask{id: late[i], key: key})
			}
			bound := func() {
				t.Helper()
				if got, lines := f.repo.DispatchFootprint(), len(f.repo.lines[queueKey(cmd, countTenant, 0)].lines); got.Hints > hintCap+lines {
					t.Fatalf("%d hints in memory with a bound of %d and %d lines", got.Hints, hintCap, lines)
				}
			}
			f.expectTaken(t, cmd, "busy1", "late-0", "late-1", "late-2", "late-5", "late-8", "late-11", "")
			for i := 2; i <= busy; i++ {
				bound()
				f.run(t, completeIt, cmd, fmt.Sprint("busy", i-1))
				f.expectTaken(t, cmd, fmt.Sprint("busy", i), "")
			}
			f.run(t, completeIt, cmd, "late-0", "late-1", "late-2", "late-5", "late-8", "late-11", fmt.Sprint("busy", busy))
			for i := 3; i < others; i += 3 {
				f.expectTaken(t, cmd, late[i], late[i+1], "")
				f.run(t, completeIt, cmd, late[i], late[i+1])
			}
			f.expectTaken(t, cmd, "")
			f.expectNoKeys(t)
		})
	}
}

// A claim that cannot commit gives its hint back. When the queue is full by then
// it goes back in storage to that hint, while it still has later ones in memory.
// The lines must not leave the entries they lack to it: the later hints would go
// first, and then later tasks of the same key.
func TestHintThatComesBackToAFullQueue(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-late-hint")
	start := func(t *testing.T) *changeFixture {
		t.Helper()
		f := newChangeFixture(t)
		f.serve(f.db, 6, f.repo.clock) // three of them for the lines
		withPolicy(string(cmd), orderedPolicy, f.db)
		return f
	}
	// giveBack returns two hints. The second one finds the queue full.
	giveBack := func(t *testing.T, f *changeFixture, second, first takenHint) {
		t.Helper()
		f.repo.letGo(countTenant, heldHint{cmd: cmd, hint: second}, true)
		f.repo.letGo(countTenant, heldHint{cmd: cmd, hint: first}, true)
		key := queueKey(cmd, countTenant, 0)
		if from := f.repo.overflow[key].from; from != first.seq || f.repo.queues[key].latest < from {
			t.Fatalf("setup: the queue goes on from %d after %d, want it to go back to %d", from, f.repo.queues[key].latest, first.seq)
		}
	}

	// The line reads from an entry that lies behind the mark of the queue.
	t.Run("a line behind it", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		f.createKeyed(t, cmd, inKey("a", 0, 1)...)
		f.expectTaken(t, cmd, "a1")
		f.createKeyed(t, cmd, keyedTask{id: "first"}, keyedTask{id: "second"})
		first, second := f.takeInHand(t, cmd), f.takeInHand(t, cmd)
		f.createKeyed(t, cmd, inKey("a", 0, 5)[1:]...) // the line lacks a5
		f.createKeyed(t, cmd, keyedTask{id: "due", key: "a", delay: 30 * time.Second})
		f.createKeyed(t, cmd, inKey("", 0, 9)...)
		f.expectTaken(t, cmd, "1", "2", "3")
		giveBack(t, f, second, first)
		for i := 1; i < 4; i++ {
			f.run(t, completeIt, cmd, fmt.Sprint("a", i))
			f.expectTaken(t, cmd, fmt.Sprint("a", i+1))
		}
		f.run(t, completeIt, cmd, "a4")
		f.skew += 40 * time.Second
		f.expectTaken(t, cmd, "a5", "4", "5")
		f.run(t, completeIt, cmd, "a5")
		f.expectTaken(t, cmd, "second", "first", "due", "6")
	})

	// A line reads from an entry before that mark and gets as far as the mark. What
	// the line of the other key lacks lies behind it.
	t.Run("a line before it and one behind it", func(t *testing.T) {
		t.Parallel()
		f := start(t)
		f.createKeyed(t, cmd, slices.Concat(inKey("a", 0, 1), inKey("b", 0, 1))...)
		f.expectTaken(t, cmd, "a1", "b1")
		f.createKeyed(t, cmd, inKey("a", 0, 6)[1:]...) // the line lacks a5 and a6
		f.createKeyed(t, cmd, keyedTask{id: "first"})
		first := f.takeInHand(t, cmd)
		f.createKeyed(t, cmd, keyedTask{id: "second"})
		second := f.takeInHand(t, cmd)
		f.createKeyed(t, cmd, inKey("b", 0, 4)[1:]...) // the line lacks b3 and b4
		f.createKeyed(t, cmd, inKey("", 0, 9)...)
		f.expectTaken(t, cmd, "1")
		giveBack(t, f, second, first)
		for i := 1; i < 5; i++ {
			f.run(t, completeIt, cmd, fmt.Sprint("a", i))
			f.expectTaken(t, cmd, fmt.Sprint("a", i+1))
		}
		f.run(t, completeIt, cmd, "b1")
		f.expectTaken(t, cmd, "b2")
		f.run(t, completeIt, cmd, "b2")
		f.expectTaken(t, cmd, "b3", "2")
		f.run(t, completeIt, cmd, "b3", "a5")
		f.expectTaken(t, cmd, "a6", "b4", "3", "second", "first", "4")
	})
}

// takeInHand takes the next hint, as a claim does before it reads the task.
func (f *countFixture) takeInHand(t *testing.T, cmd domain.Command) takenHint {
	t.Helper()
	view, err := f.repo.lookAt(context.Background(), cmd, countTenant)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := f.repo.popHintWithinBudget(context.Background(), cmd, countTenant, 0, &view, nil)
	if !ok {
		t.Fatal("there is no hint to take")
	}
	return h
}

// A claim reads a bounded part of the store. It says that there is more, so that
// a claim that waits comes back for it.
func TestClaimReadsABoundedPartOfALongLine(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-bounded")
	f := newChangeFixture(t)
	f.serve(f.db, 4, f.repo.clock)
	b := f.db.Batch()
	entries := (readsPerLook + 1) * entriesPerRead
	for i := range entries {
		task := &domain.Task{ID: fmt.Sprintf("a%06d", i), Command: cmd, TenantID: countTenant, Status: domain.StatusPending, ConcurrencyKey: "a"}
		if err := setReady(b, task, f.db.NextSeq()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.CommitBatch(b); err != nil {
		t.Fatal(err)
	}
	f.repo.drainHintsLocked()
	if err := f.db.waiting.recount(f.repo.recoverQueues); err != nil {
		t.Fatal(err)
	}
	f.createKeyed(t, cmd, keyedTask{id: "other", key: "b"})
	room := f.db.Leases.enterAnywayLocked(keyRef{queue: refOf(cmd, countTenant), name: "a"}) // the key is full
	view := func() queueView {
		v, err := f.repo.lookAt(context.Background(), cmd, countTenant)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := view()
	waiting := f.repo.ClaimWaiter([]domain.Command{cmd}, countTenant).(*claimWaiter)
	if h, ok := f.repo.popHintWithinBudget(context.Background(), cmd, countTenant, 0, &first, nil); ok || first.reads != readsPerLook || first.ready != 0 {
		t.Fatalf("a claim took %q after %d reads, want %d reads and nothing", h.id, first.reads, readsPerLook)
	}
	if waiting.sleep() {
		t.Fatal("the claim sleeps in front of the tasks it has not looked at")
	}
	closeAll([]*claimWaiter{waiting})
	second := view()
	h, ok := f.repo.popHintWithinBudget(context.Background(), cmd, countTenant, 0, &second, nil)
	if !ok || h.id != "other" || second.reads > 3 {
		t.Fatalf("the next claim took %q after %d reads, want the task behind the line after a few", h.id, second.reads)
	}
	f.repo.giveBack(&h)
	f.db.Leases.leaveKey(room)
}

// The lines of the keys and the room in them are found again after a restart and
// after a change of leader.
func TestKeysSurviveARestart(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-restart")
	prepare := func(t *testing.T, f *changeFixture) {
		t.Helper()
		withPolicy(string(cmd), orderedPolicy, f.db)
		f.createKeyed(t, cmd, slices.Concat(inKey("a", 0, 3), inKey("b", 0, 2), inKey("c", 4, 2))...)
		f.expectTaken(t, cmd, "a1", "b1", "c1", "")
		f.run(t, nackLater, cmd, "b1")
		f.run(t, nackIt, cmd, "c1")
	}
	check := func(t *testing.T, f *changeFixture) {
		t.Helper()
		f.expectTaken(t, cmd, "c1", "")
		requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 2, Parked: 4, Held: 1})
		f.createKeyed(t, cmd, keyedTask{id: "b3", key: "b"}) // behind b1, which has an old sequence
		f.run(t, completeIt, cmd, "a1")
		f.expectTaken(t, cmd, "a2", "")
		f.skew += 30 * time.Second
		f.expectTaken(t, cmd, "b1", "")
		f.run(t, completeIt, cmd, "b1", "c1")
		f.expectTaken(t, cmd, "b2", "c2", "")
		f.run(t, completeIt, cmd, "a2", "b2", "c2")
		f.expectTaken(t, cmd, "a3", "b3", "")
		f.run(t, completeIt, cmd, "a3", "b3")
		f.expectNoKeys(t)
	}
	t.Run("restart", func(t *testing.T) {
		t.Parallel()
		f, dir := newChangeFixture(t), t.TempDir()
		f.open(t, dir, limits.Limits{})
		prepare(t, f)
		if err := f.db.Close(); err != nil {
			t.Fatal(err)
		}
		f.open(t, dir, limits.Limits{})
		withPolicy(string(cmd), orderedPolicy, f.db)
		check(t, f)
	})
	t.Run("change of leader", func(t *testing.T) {
		t.Parallel()
		f := newChangeFixture(t)
		repl := &electedReplicator{barrierReplicator: &barrierReplicator{
			ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: f.db.Raw()},
			leadershipFeed:              newLeadershipFeed(t),
		}}
		repl.epoch.Store(1)
		f.db.AttachReplicator(repl)
		prepare(t, f)
		repl.epoch.Add(1)
		check(t, f)
	})
}

// open gives the fixture the store in dir, as a server does that starts there with
// the given limits.
func (f *changeFixture) open(t *testing.T, dir string, declared limits.Limits) {
	t.Helper()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f.db == db { // it is still open
			_ = db.Close()
		}
	})
	db.CountWaitingIn(NewWaitingTasks(declared))
	f.serve(db, maxHintsPerQueue, f.repo.clock)
}

// A dead letter leaves its key. Requeued, it goes to the end of its line, because
// the later tasks have gone on without it.
func TestRequeuedDeadLetterGoesToTheEnd(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-dead-letter")
	for _, requeue := range []change{requeueIt, requeueAll} {
		t.Run(requeue.name, func(t *testing.T) {
			t.Parallel()
			f := newChangeFixture(t)
			withPolicy(string(cmd), orderedPolicy, f.db)
			f.createKeyed(t, cmd, inKey("a", 0, 3)...)
			f.expectTaken(t, cmd, "a1")
			f.run(t, failIt, cmd, "a1")
			f.expectTaken(t, cmd, "a2", "")
			f.run(t, requeue, cmd, "a1")
			f.expectTaken(t, cmd, "")
			f.run(t, completeIt, cmd, "a2")
			f.expectTaken(t, cmd, "a3", "")
			f.run(t, completeIt, cmd, "a3")
			f.expectTaken(t, cmd, "a1", "")
			if task := f.stored(t, "a1"); task.ConcurrencyKey != "a" {
				t.Fatalf("the requeued task lost its key: %+v", task)
			}
		})
	}
}

// The copy of a dead letter in another queue has no concurrency key. So the copies
// of a key wait for nothing, not even where the queue is ordered, and the next task
// of the key starts in its own queue.
func TestCopyOfADeadLetterHasNoKey(t *testing.T) {
	t.Parallel()
	const cmd, dead = domain.Command("key-copies"), domain.Command("key-copies-dead")
	f := newPolicyFixture(t)
	ordered := queuetopic.Policy{PriorityTiers: []int{0}, Dispatch: orderedPolicy.Dispatch}
	f.topic(t, string(dead), ordered)
	ordered.DeadLetterTopicRef = string(dead)
	f.topic(t, string(cmd), ordered)
	f.createKeyed(t, cmd, inKey("a", 1, 3)...)
	for _, id := range []string{"a1", "a2"} {
		f.expectTaken(t, cmd, id, "")
		f.run(t, lastNackIt, cmd, id)
	}
	for _, id := range []string{"a1", "a2"} {
		task := f.claim(t, dead)
		if task == nil || task.DeadLetter == nil || task.DeadLetter.TaskID != id {
			t.Fatalf("claimed %+v, want the copy of %s", task, id)
		}
		if task.ConcurrencyKey != "" || task.ConcurrencyLimit != 0 {
			t.Fatalf("the copy of %s has the key %q with the limit %d", id, task.ConcurrencyKey, task.ConcurrencyLimit)
		}
	}
	f.expectTaken(t, cmd, "a3", "")
}

// A parked task waits for a worker like any other. It counts toward the quota of
// its queue, and a create that the quota refuses leaves nothing behind.
func TestParkedTasksCountTowardTheQuota(t *testing.T) {
	t.Parallel()
	const cmd, quota = domain.Command("key-quota"), 3
	f, dir := newChangeFixture(t), t.TempDir()
	waiting := func(when string, want int64) {
		t.Helper()
		requireCounted(t, when, f.db.waiting.tasks, f.db)
		if got := f.db.waiting.tasks.Of(cmd, countTenant); got != (WaitingCount{Ready: want}) {
			t.Fatalf("%s: %+v wait, want %d ready ones", when, got, want)
		}
	}
	refused := func(when string, task keyedTask) {
		t.Helper()
		before := storeContents(t, f.db)
		lines, parked := len(f.repo.lines), f.repo.parkedIn(refOf(cmd, countTenant))
		ctx := coretask.WithConcurrency(context.Background(), task.key, task.limit)
		if _, err := f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 5, "", "", task.id, time.Time{}, countTenant); !errors.Is(err, domain.ErrQueueFull) {
			t.Fatalf("%s: create of %s: %v, want %s", when, task.id, err, domain.ErrQueueFull.Code)
		}
		if after := storeContents(t, f.db); !maps.Equal(after, before) {
			t.Fatalf("%s: the refused create of %s wrote something", when, task.id)
		}
		if len(f.repo.lines) != lines || f.repo.parkedIn(refOf(cmd, countTenant)) != parked || len(f.repo.hintKeys) != 0 {
			t.Fatalf("%s: the refused create of %s left a hint: lines %v, hints with a key %v", when, task.id, f.repo.lines, f.repo.hintKeys)
		}
	}

	f.open(t, dir, limits.Limits{MaxQueuedPerQueue: quota})
	f.createKeyed(t, cmd, inKey("a", 1, quota)...)
	f.expectTaken(t, cmd, "a1", "")
	f.expectParked(t, cmd, 1, quota-1, 0)
	waiting("while two are parked", quota-1)
	f.createKeyed(t, cmd, keyedTask{id: "a4", key: "a"})
	f.expectTaken(t, cmd, "")
	refused("a full queue", keyedTask{id: "a5", key: "a"})
	refused("a full queue", keyedTask{id: "b1", key: "b"})
	waiting("after the refusals", quota)

	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t, dir, limits.Limits{MaxQueuedPerQueue: quota})
	waiting("after a restart", quota)
	f.expectTaken(t, cmd, "") // a1 still runs
	refused("a full queue after a restart", keyedTask{id: "b1", key: "b"})

	f.run(t, purgeReady, cmd, "every")
	waiting("after a purge", 0)
	requireInFlight(t, f.repo, cmd, countTenant, domain.DispatchStats{InFlight: 1})
	f.createKeyed(t, cmd, keyedTask{id: "b1", key: "b"})
	f.expectTaken(t, cmd, "b1", "")
	f.run(t, completeIt, cmd, "a1", "b1")
	waiting("at the end", 0)
	f.expectNoKeys(t)
}

// When so many lines wait for a claim that they fill the memory, the delayed
// tasks of the queue stay where they are for a moment. None is forgotten.
func TestDueTasksWaitForRoomInMemory(t *testing.T) {
	t.Parallel()
	const cmd, tasks = domain.Command("key-crowded"), 9
	f := newChangeFixture(t)
	f.serve(f.db, 4, f.repo.clock)
	withPolicy(string(cmd), orderedPolicy, f.db)
	var want []string
	for i := range tasks {
		want = append(want, fmt.Sprint("task-", i))
		f.createKeyed(t, cmd, keyedTask{id: want[i], key: fmt.Sprint("k", i), delay: time.Second})
	}
	f.skew += time.Minute
	var moves [4]int
	for i := range moves {
		moved, err := f.repo.moveDueDelayedForTenant(context.Background(), cmd, 1, countTenant)
		if err != nil {
			t.Fatal(err)
		}
		moves[i] = moved
	}
	if moves != [4]int{1, 1, 0, 0} {
		t.Fatalf("moved %v; two lines are half of a bound of four, and no task goes next to them", moves)
	}
	var got []string
	for range tasks {
		if id := f.take(t, cmd); id != "" {
			got = append(got, id)
		}
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

// The return of a claim that did not reach its worker, Release, undoes the claim
// also in the line.
func TestReleasedClaimGoesBackToItsPlace(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("key-release")
	f := newChangeFixture(t)
	withPolicy(string(cmd), orderedPolicy, f.db)
	f.createKeyed(t, cmd, inKey("a", 0, 2)...)
	for range 3 {
		claimed := f.claim(t, cmd)
		if claimed == nil || claimed.ID != "a1" {
			t.Fatalf("claimed %+v, want a1", claimed)
		}
		if returned := f.release(t, claimed, coretask.Limits{MaxAttempts: 3}); !returned.Deferred {
			t.Fatalf("the claim counts as a delivery: %+v", returned)
		}
	}
	f.expectTaken(t, cmd, "a1", "")
}
