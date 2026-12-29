package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A repeated create in a topic with an absolute deadline gets the task of the first one,
// once it is sure that this task lasts, and only if it asks for the same task. The number
// of shards makes no difference, and neither does a batch.

// naming is a way to say that a create repeats an earlier one: what the first create
// brings, and what the others do. n is the number of the task.
type naming struct {
	first, again func(c *coretask.Create, n int)
}

func sameName(name func(c *coretask.Create, n int)) naming { return naming{name, name} }

var namings = map[string]naming{
	"ID":                sameName(func(c *coretask.Create, n int) { c.TaskID = fmt.Sprint("name-", n) }),
	"idempotency key":   sameName(func(c *coretask.Create, n int) { c.IdempotencyKey = tenantKey(fmt.Sprint("key-", n)) }),
	"deduplication key": sameName(func(c *coretask.Create, n int) { c.DeduplicationKey = fmt.Sprint("key-", n) }),
	"key within a line": sameName(func(c *coretask.Create, n int) { c.IdempotencyKey = tenantKey(fmt.Sprint("key-", n)); joinLine(c) }),
	"key of an old build": {
		// Releases up to v0.5.15 stored the key without the tenant, so on another shard.
		first: func(c *coretask.Create, n int) { c.IdempotencyKey = fmt.Sprint("key-", n) },
		again: func(c *coretask.Create, n int) { c.IdempotencyKey = tenantKey(fmt.Sprint("key-", n)) },
	},
}

func joinLine(c *coretask.Create) { c.Context = domain.WithConcurrency(c.Context, "line", 100) }

// repeats is a node on which creates of tasks with a deadline are repeated.
type repeats struct {
	*waitingWorld
	naming
}

// forEachNaming runs do for every way to name a create, on nodes with one shard and with
// three.
func forEachNaming(t *testing.T, do func(t *testing.T, w repeats)) {
	t.Helper()
	for name, how := range namings {
		for _, shards := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s, %d shards", name, shards), func(t *testing.T) {
				t.Parallel()
				w := repeats{newWaitingWorld(t, shards, true, 0), how}
				w.settle(t)
				do(t, w)
			})
		}
	}
}

// creates returns a create for each task from the number from up to the number to.
func (w repeats) creates(name func(c *coretask.Create, n int), from, to int) []coretask.Create {
	creates := plainCreates(absoluteTestTopic, to-from)
	for i := range creates {
		creates[i].TenantID = gateTenant
		creates[i].Context = domain.WithTaskExpiry(creates[i].Context, w.now().Add(time.Hour))
		name(&creates[i], from+i)
	}
	return creates
}

// TestARepeatedCreateHasToAskForTheSameTask: a create with another payload does not get
// the task, and one without a deadline is wrong by itself. Nothing is written for them.
func TestARepeatedCreateHasToAskForTheSameTask(t *testing.T) {
	forEachNaming(t, func(t *testing.T, w repeats) {
		t.Helper()
		mustCreateAll(t, w.tasks.EnqueueMany(w.creates(w.first, 0, 1)))
		other, without := w.creates(w.again, 0, 1), w.creates(w.again, 0, 1)
		other[0].Payload = `{"other":true}`
		without[0].Context = domain.WithTaskExpiry(without[0].Context, time.Time{})
		for what, tc := range map[string]struct {
			creates []coretask.Create
			want    error
		}{
			"another payload": {other, domain.ErrTaskIDConflict},
			"no deadline":     {without, domain.ErrInvalidRequest},
		} {
			for way, create := range map[string]func([]coretask.Create) []coretask.Created{
				"alone":      func(c []coretask.Create) []coretask.Created { return enqueueEach(w.tasks, c) },
				"in a batch": w.tasks.EnqueueMany,
			} {
				var got []coretask.Created
				commits := countCommits(w.waitingWorld, func() { got = create(tc.creates) })
				if !errors.Is(got[0].Err, tc.want) || got[0].Task != nil {
					t.Errorf("%s, %s: %+v, %v", what, way, got[0].Task, got[0].Err)
				}
				if slices.Max(commits) != 0 {
					t.Errorf("%s, %s: %v commits", what, way, commits)
				}
			}
		}
	})
}

// TestARepeatedBatchTakesOneCommitForEachShard: as the first one did, also when some of
// its creates are new.
func TestARepeatedBatchTakesOneCommitForEachShard(t *testing.T) {
	const known, all = 20, 40
	forEachNaming(t, func(t *testing.T, w repeats) {
		t.Helper()
		tasks := map[int]string{}
		create := func(what string, creates []coretask.Create) {
			t.Helper()
			var created []coretask.Created
			commits := countCommits(w.waitingWorld, func() { created = w.tasks.EnqueueMany(creates) })
			mustCreateAll(t, created)
			want := make([]int, len(w.shards))
			for i, c := range created {
				want[w.tasks.shardOf(c.Task.ID)] = 1
				if id, repeated := tasks[i]; repeated && id != c.Task.ID {
					t.Errorf("%s: create %d got the task %s, want %s", what, i, c.Task.ID, id)
				}
				tasks[i] = c.Task.ID
			}
			if !slices.Equal(commits, want) {
				t.Errorf("%s: %v commits, want %v", what, commits, want)
			}
		}
		create("the first batch", w.creates(w.first, 0, known))
		create("the same again", w.creates(w.again, 0, known))
		create("with new creates", w.creates(w.again, 0, all))
		create("all again", w.creates(w.again, 0, all))
		requireCounted(t, "after the batches", w.waiting, w.dbs()...)
	})
}

// TestNobodyGetsATaskThatMayNotLast: the first commit has failed, and this node has its
// tasks nevertheless. So has the second create, which finds them. Only a commit that
// works makes them a receipt, and then a worker gets them too.
func TestNobodyGetsATaskThatMayNotLast(t *testing.T) {
	const tasks = 12
	unsure := domain.ErrOutcomeUnknown.Withf("nobody answered")
	forEachNaming(t, func(t *testing.T, w repeats) {
		t.Helper()
		fail := func(err error) {
			for _, shard := range w.shards {
				shard.leader.unsure = err
			}
		}
		fail(unsure)
		for _, name := range []func(c *coretask.Create, n int){w.first, w.again, w.again} {
			for i, c := range w.tasks.EnqueueMany(w.creates(name, 0, tasks)) {
				if !errors.Is(c.Err, unsure) || c.Task != nil {
					t.Fatalf("create %d got %+v, %v while no commit works", i, c.Task, c.Err)
				}
			}
			if c := enqueueEach(w.tasks, w.creates(name, 0, 1))[0]; !errors.Is(c.Err, unsure) || c.Task != nil {
				t.Fatalf("a create by itself got %+v, %v while no commit works", c.Task, c.Err)
			}
		}
		fail(nil)
		created := w.tasks.EnqueueMany(w.creates(w.again, 0, tasks))
		mustCreateAll(t, created)
		claimed, err := w.tasks.ClaimMany(context.Background(), countWorker, []domain.Command{absoluteTestTopic}, 60, tasks+1, 50, 3, gateTenant)
		if err != nil || len(claimed) != tasks {
			t.Fatalf("a worker got %d of %d tasks, %v", len(claimed), tasks, err)
		}
	})
}
