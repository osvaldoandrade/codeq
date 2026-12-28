package pebble

import (
	"context"
	"strings"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// sampledQueue returns what a sample of the shard says about a queue of countTenant.
// It is empty when the queue is not in the sample.
func sampledQueue(t *testing.T, repo *TaskRepository, cmd domain.Command) metrics.Queue {
	t.Helper()
	sample, err := repo.SampleQueues()
	if err != nil || !repo.Describes(sample) {
		t.Fatalf("the shard is not sampled: %v", err)
	}
	var found metrics.Queue
	for _, q := range sample.Queues {
		if strings.EqualFold(q.Command, string(cmd)) && q.Tenant == countTenant {
			found = q
		}
	}
	return found
}

// expectSampled holds a sample to the statistics of the queue, and its age to want.
func (f *countFixture) expectSampled(t *testing.T, when string, cmd domain.Command, want time.Duration) {
	t.Helper()
	got := sampledQueue(t, f.repo, cmd)
	stats, err := f.repo.QueueStats(context.Background(), cmd, countTenant)
	if err != nil {
		t.Fatal(err)
	}
	if got.Ready != stats.Ready || got.Delayed != stats.Delayed || got.InProgress != stats.InProgress || got.DeadLetters != stats.DLQ || got.Paused != stats.Paused {
		t.Errorf("%s: sampled %+v, the statistics are %+v", when, got, *stats)
	}
	if got.OldestReady != want {
		t.Errorf("%s: the oldest ready task waits for %v, want %v", when, got.OldestReady, want)
	}
	if got != (metrics.Queue{}) && got.Command != string(cmd) {
		t.Errorf("%s: the queue of %s has the command %q", when, cmd, got.Command)
	}
}

// movableClock gives the fixture a clock that only the test moves.
func (f *countFixture) movableClock() (pass func(time.Duration)) {
	now := time.Now().Truncate(time.Second)
	f.repo.clock = func() time.Time { return now }
	return func(d time.Duration) { now = now.Add(d) }
}

func TestTheAgeOfAQueueIsThatOfTheTaskThatWaitsLongest(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("Ages")
	f := newCountFixture(t)
	pass := f.movableClock()
	nack := func(id string, how coretask.Nack) {
		t.Helper()
		if _, err := f.repo.Nack(context.Background(), id, countWorker, countTenant, how, coretask.Limits{MaxAttempts: 10}); err != nil {
			t.Fatal(err)
		}
	}
	f.expectSampled(t, "without a task", cmd, 0)

	f.createNamed(t, "patient", cmd, 0, time.Time{})
	pass(10 * time.Second)
	f.createNamed(t, "urgent", cmd, 9, time.Time{})
	f.createNamed(t, "later", cmd, 9, f.repo.now().Add(20*time.Second))
	pass(5 * time.Second)
	f.expectSampled(t, "with another priority in front", cmd, 15*time.Second)
	f.remove(t, "patient")
	f.createNamed(t, "patient", cmd, 0, time.Time{})
	f.expectSampled(t, "with another priority behind", cmd, 5*time.Second)

	f.expectTaken(t, cmd, "urgent", "patient")
	f.expectSampled(t, "when no task is ready", cmd, 0)

	pass(18 * time.Second)
	f.expectSampled(t, "when a delayed task is due and nobody has asked for it", cmd, 3*time.Second)
	nack("urgent", coretask.Nack{})
	f.expectSampled(t, "when a task has come back behind a due one", cmd, 3*time.Second)

	f.expectTaken(t, cmd, "urgent")
	f.expectSampled(t, "when the claim has made the due one ready", cmd, 3*time.Second)
	f.expectTaken(t, cmd, "later")
	nack("later", coretask.Nack{NotRetryable: true})
	nack("patient", coretask.Nack{DelaySeconds: 30})
	pass(7 * time.Second)
	f.expectSampled(t, "with a dead letter and a task that waits for its time", cmd, 0)

	nack("urgent", coretask.Nack{})
	pass(4 * time.Second)
	f.expectSampled(t, "with a task that came back", cmd, 4*time.Second)
	pass(-time.Minute)
	f.expectSampled(t, "by a clock that is behind", cmd, 0)
}

// An older release could leave entries behind that lead to no task of the queue. A
// claim drops them. Until one comes they say nothing about the wait.
func TestEntriesWithoutATaskHaveNoAge(t *testing.T) {
	t.Parallel()
	const cmd, other = domain.Command("left-behind"), domain.Command("somewhere-else")
	f := newChangeFixture(t)
	pass := f.movableClock()
	f.createNamed(t, "elsewhere", other, 0, time.Time{})
	pass(30 * time.Second)
	f.createNamed(t, "held", cmd, 0, time.Time{})
	f.expectTaken(t, cmd, "held")
	pass(20 * time.Second)
	due := unixSeconds(f.repo.now()) - 20
	f.put(t,
		KeyPending(cmd, countTenant, 3, 1, "gone"), KeyPending(cmd, countTenant, 3, 2, "elsewhere"), KeyPending(cmd, countTenant, 3, 3, "held"),
		KeyDelayed(cmd, countTenant, due, "gone"), KeyDelayed(cmd, countTenant, due, "held"))
	if q := sampledQueue(t, f.repo, cmd); q.Ready != 3 || q.Delayed != 2 || q.OldestReady != 0 {
		t.Fatalf("only entries without a task: %+v", q)
	}
	f.createNamed(t, "ready", cmd, 3, time.Time{})
	pass(6 * time.Second)
	if q := sampledQueue(t, f.repo, cmd); q.OldestReady != 6*time.Second {
		t.Fatalf("with a task behind them: %+v", q)
	}
}

// On an ordered queue a task comes back to its place in front of tasks that have
// waited longer for the key.
func TestTheAgeOfAnOrderedQueueIsNotThatOfItsFirstTask(t *testing.T) {
	t.Parallel()
	const cmd = domain.Command("ages-in-order")
	f := newChangeFixture(t)
	pass := f.movableClock()
	withPolicy(string(cmd), orderedPolicy, f.db)
	f.createKeyed(t, cmd, inKey("a", 0, 3)...)
	f.expectTaken(t, cmd, "a1")
	pass(40 * time.Second)
	if _, err := f.repo.Nack(context.Background(), "a1", countWorker, countTenant, coretask.Nack{}, coretask.Limits{MaxAttempts: 10}); err != nil {
		t.Fatal(err)
	}
	pass(2 * time.Second)
	f.expectSampled(t, "with the first task back", cmd, 42*time.Second)
	f.expectTaken(t, cmd, "a1", "")
	f.expectSampled(t, "with two parked tasks", cmd, 42*time.Second)
}

// The shard with the records of the paused queues reports them, also one that has no
// task. The tasks of a paused queue wait for an administrator, so nothing says that
// they wait for a worker.
func TestAPausedQueueIsSampledWithoutAnAge(t *testing.T) {
	t.Parallel()
	const cmd, empty = domain.Command("held-back"), domain.Command("Never-Used")
	first, second := newCountFixture(t), newCountFixture(t)
	states := openStates(t, first.db, second.db)
	for _, f := range []*countFixture{first, second} {
		pass := f.movableClock()
		f.enqueue(t, cmd, 3)
		if _, err := f.repo.Enqueue(context.Background(), cmd, `{}`, 0, "", 3, "", "", "", f.repo.now().Add(time.Second), countTenant); err != nil {
			t.Fatal(err)
		}
		pass(time.Minute)
		f.expectSampled(t, "before the pause", cmd, time.Minute)
	}
	mustPause(t, states, cmd, countTenant)
	mustPause(t, states, empty, countTenant)

	if q := sampledQueue(t, first.repo, cmd); !q.Paused || q.Ready != 1 || q.Delayed != 1 || q.OldestReady != 0 {
		t.Errorf("in the shard with the records: %+v", q)
	}
	if q := sampledQueue(t, second.repo, cmd); q.Paused || q.Ready != 1 || q.Delayed != 1 || q.OldestReady != 0 {
		t.Errorf("in the other shard: %+v", q)
	}
	// Nobody has said yet how the clients spell this one.
	if q := sampledQueue(t, first.repo, empty); q != (metrics.Queue{Command: "never-used", Tenant: countTenant, Paused: true}) {
		t.Errorf("a paused queue without a task: %+v", q)
	}
	mustResume(t, states, cmd, countTenant)
	first.expectSampled(t, "after the pause", cmd, time.Minute)
}

// A sample is worth something only in the leadership in which it was taken. The next
// leader has one as soon as it has counted the shard.
func TestASampleBelongsToALeadership(t *testing.T) {
	t.Parallel()
	shard, _ := newLedStore(t)
	const cmd = domain.Command("sampled-by-the-leader")
	create := func() {
		t.Helper()
		if _, err := shard.repo.Enqueue(context.Background(), cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, countTenant); err != nil {
			t.Fatal(err)
		}
	}
	take := func() QueueSample {
		t.Helper()
		sample, err := shard.repo.SampleQueues()
		if err != nil {
			t.Fatal(err)
		}
		return sample
	}
	samples := map[string]QueueSample{}
	expect := func(when, current string) {
		t.Helper()
		for name, sample := range samples {
			if shard.repo.Describes(sample) != (name == current) {
				t.Errorf("%s: the sample %q describes the shard: %v", when, name, name != current)
			}
		}
	}
	create()
	samples["first leadership"] = take()
	expect("in the first leadership", "first leadership")

	shard.leader.epoch.Add(1)
	samples["not counted"] = take()
	expect("before the next leader has counted its shard", "")
	create()
	expect("after that", "")
	if q := sampledQueue(t, shard.repo, cmd); q.Ready != 2 {
		t.Errorf("the next leader samples %+v", q)
	}
	samples["second leadership"] = take()
	expect("in the second leadership", "second leadership")

	shard.leader.lose(t, shard.db)
	samples["lost"] = take()
	expect("without the lead", "")
	if n := len(samples["not counted"].Queues) + len(samples["lost"].Queues); n != 0 {
		t.Errorf("a node samples %d queues that it does not lead", n)
	}
}
