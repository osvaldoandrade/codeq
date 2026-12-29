package pebble

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestOutboxesOfAllShards: an administrator lists the callbacks of every shard as
// one listing, and the ID of a callback is enough to deliver it again.
func TestOutboxesOfAllShards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	shards := []*outboxFixture{newOutboxFixture(t), newOutboxFixture(t), newOutboxFixture(t)}
	all := make(Outboxes, len(shards))
	for i, shard := range shards {
		all[i] = shard.outbox
	}
	given := map[string]string{} // the IDs of the callbacks by the task
	for i := range 12 {
		taskID := "t-" + strconv.Itoa(i)
		shard := shards[shardOf(taskID, len(shards))]
		d := shard.owe(t, outboxTenant, taskID, outboxHook, outboxEpoch)
		if _, kept, err := shard.outbox.GiveUp(ctx, d, d); err != nil || !kept {
			t.Fatalf("give up: %v, %v", kept, err)
		}
		given[taskID] = d.ID
	}
	for i, shard := range shards {
		if len(shard.list(t, outboxTenant, callback.StateFailed)) == 0 {
			t.Fatalf("shard %d has none of the callbacks, so the test proves nothing", i)
		}
	}
	tasksIn := func(state callback.State, limit int) (tasks []string) {
		t.Helper()
		for cursor, pages := "", 0; pages <= 2*len(given); pages++ {
			page, err := all.List(ctx, outboxTenant, state, limit, cursor)
			if err != nil || len(page.Deliveries) > limit {
				t.Fatalf("a page of %d has %d callbacks, %v", limit, len(page.Deliveries), err)
			}
			for _, d := range page.Deliveries {
				tasks = append(tasks, d.TaskID)
			}
			if cursor = page.NextCursor; cursor == "" {
				slices.Sort(tasks)
				return tasks
			}
		}
		t.Fatalf("the listing in pages of %d does not end", limit)
		return nil
	}
	var want []string
	for taskID := range given {
		want = append(want, taskID)
	}
	slices.Sort(want)
	for _, limit := range []int{1, 2, 5, 12, 100} {
		if got := tasksIn(callback.StateFailed, limit); !slices.Equal(got, want) {
			t.Errorf("in pages of %d the listing has %v, want %v", limit, got, want)
		}
	}
	if _, err := all.List(ctx, outboxTenant, callback.StateFailed, 5, "none"); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Errorf("a cursor that is none: %v", err)
	}

	for taskID, eventID := range given {
		if err := all.Redeliver(ctx, outboxTenant, eventID); err != nil {
			t.Errorf("redeliver the callback of %s: %v", taskID, err)
		}
	}
	if left := tasksIn(callback.StateFailed, 100); len(left) != 0 {
		t.Errorf("still given up: %v", left)
	}
	if got := tasksIn(callback.StatePending, 100); !slices.Equal(got, want) {
		t.Errorf("pending: %v, want %v", got, want)
	}
	for _, id := range []string{"", "t-1", callback.EventID(&domain.Task{ID: "t-1"})} {
		if err := all.Redeliver(ctx, outboxTenant, id); !errors.Is(err, ErrNoCallback) {
			t.Errorf("redeliver %q: %v", id, err)
		}
	}
}
