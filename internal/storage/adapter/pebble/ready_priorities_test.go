package pebble

import (
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
)

// A claim visits only the priorities readyPriorities names, so the set must
// hold every priority with a task and none of another queue.
func TestReadyPriorities(t *testing.T) {
	t.Parallel()
	repo := newTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5, 1) // one hint per queue in memory
	require := func(want ...int) {
		t.Helper()
		got := repo.readyPriorities(dlqCmd, dlqTenant)
		wanted := map[int]bool{}
		for _, prio := range want {
			wanted[prio] = true
		}
		for prio := coretask.MinPriority; prio <= coretask.MaxPriority; prio++ {
			if got.has(prio) != wanted[prio] {
				t.Fatalf("ready priorities %010b, want %v", got, want)
			}
		}
	}
	require()
	enqueueTask(t, repo, 7, time.Time{}, dlqOtherTenant)
	require()
	for _, prio := range []int{coretask.MinPriority, 4, 4, coretask.MaxPriority} {
		enqueueTask(t, repo, prio, time.Time{}, dlqTenant)
	}
	require(coretask.MinPriority, 4, coretask.MaxPriority)

	// The second task of priority 4 is known to storage only. The priority
	// stays in the set when the first is taken, or nobody would refill it.
	for _, left := range [][]int{{coretask.MinPriority, 4}, {coretask.MinPriority, 4}, {coretask.MinPriority}, {}} {
		if _, ok := claimOne(t, repo); !ok {
			t.Fatal("a ready priority had no task")
		}
		require(left...)
	}
	if _, ok := claimOne(t, repo); ok {
		t.Fatal("claimed a task from an empty queue")
	}
}
