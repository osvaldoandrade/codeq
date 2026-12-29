package pebble

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// unnamed are the creates that leave the ID of the task to the store.
func unnamed(key string) []coretask.Create {
	creates := []coretask.Create{
		{},
		{IdempotencyKey: coretask.TenantIdempotencyKey(dedupeTenant, key)},
		{DeduplicationKey: key},
		{Context: coretask.WithConcurrency(context.Background(), key, 0)},
	}
	for i := range creates {
		c := &creates[i]
		if c.Context == nil {
			c.Context = context.Background()
		}
		c.Command, c.Payload, c.MaxAttempts, c.TenantID = keyedCmd, `{}`, 5, dedupeTenant
	}
	return creates
}

// tasksOf returns the IDs of the tasks of a shard, in the order in which they lie there.
func tasksOf(t *testing.T, shard *TaskRepository) []string {
	t.Helper()
	it, err := shard.db.Iter([]byte(pTasks), prefixUpper([]byte(pTasks)))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	var ids []string
	for valid := it.First(); valid; valid = it.Next() {
		ids = append(ids, strings.TrimPrefix(string(it.Key()), pTasks))
	}
	return ids
}

// Whoever needs many tasks of about the same age finds them side by side, however they
// were created: one by one, in a batch or for the slots of a schedule.
func TestTasksLieInTheOrderOfTheirCreation(t *testing.T) {
	t.Parallel()
	single, sharded, scheduled := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5), newShardedDedupeRepo(t), newShardedDedupeRepo(t)
	for name, store := range map[string]struct {
		repo   repository.TaskRepository
		shards []*TaskRepository
	}{
		"one shard":      {single, []*TaskRepository{single}},
		"several shards": {sharded, sharded.shards},
		"schedules":      {scheduled.OnShard(0), scheduled.shards},
	} {
		var created []string
		note := func(task *domain.Task, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			created = append(created, task.ID)
		}
		for n := range 25 {
			for _, c := range unnamed(fmt.Sprintf("alone-%d", n)) {
				note(store.repo.Enqueue(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.TenantID))
			}
			for _, made := range store.repo.EnqueueMany(unnamed(fmt.Sprintf("batch-%d", n))) {
				note(made.Task, made.Err)
			}
		}
		found := 0
		for i, shard := range store.shards {
			lie := tasksOf(t, shard)
			found += len(lie)
			want := slices.DeleteFunc(slices.Clone(created), func(id string) bool { return !slices.Contains(lie, id) })
			if !slices.Equal(lie, want) {
				t.Errorf("%s: the tasks of shard %d lie as\n%s\nand were created as\n%s", name, i, strings.Join(lie, "\n"), strings.Join(want, "\n"))
			}
		}
		if found != len(created) {
			t.Errorf("%s: %d tasks were created, and the shards have %d", name, len(created), found)
		}
	}
}

// The IDs of tasks that are created at about the same time begin alike. Their shards still
// get as many of them as with any other ID.
func TestNewTasksSpreadOverTheShards(t *testing.T) {
	t.Parallel()
	const tasks = 4000
	repo := newShardedDedupeRepo(t)
	seen := make([]int, len(repo.shards))
	for range tasks {
		seen[repo.shardOf(repo.newID(&coretask.Create{Context: t.Context()}))]++
	}
	for _, n := range seen {
		// A fair share is 1000. It is this far off in one of 100 million runs at most.
		if n < 830 || n > 1170 {
			t.Fatalf("%d tasks are spread as %v", tasks, seen)
		}
	}
}
