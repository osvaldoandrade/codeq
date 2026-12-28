package pebble

import (
	"hash/maphash"
	"slices"
	"sync"
)

// taskStripeCount is how many locks the tasks of one store share by the hash of
// their ID. Two tasks on one stripe wait for each other for no reason, so there
// are many: with 1<<16, two batches of 64 tasks have a stripe in common one time
// in sixteen, and at 8 bytes each they take 512 KiB.
const taskStripeCount = 1 << 16

// taskStripes make the changes of one task happen one after the other (ADR
// 0028). Whoever changes a stored task, or an index entry or the lease of one,
// from what it read holds the stripe of the task from that read until the
// change is committed. Without it two of them can read the same state, and the
// second one to commit undoes the first although that was acknowledged (#818).
//
// The order is always the same:
//
//  1. The leader gate. It can wait for a Raft barrier, which must not happen
//     inside a stripe.
//  2. The stripes of all the tasks of the change, in one call. Nobody takes a
//     stripe while holding another.
//  3. The read, which decides. What was read before the stripe was taken only
//     says where to look.
//  4. The commit, and the lease table after it.
//
// The in-flight mark of a task and the delayed-move flag of a bucket are taken
// before its stripe. DB.absoluteMu and TaskRepository.dispatchMu are taken
// inside it, and never the other way round.
//
// Two changes need no stripe. A create writes a task nobody else knows yet, or
// holds the lock of the ID its caller chose (EnqueueNamed). The retirement of
// tasks past their absolute deadline has a lock of its own, absoluteMu, which
// every commit of such a task passes. The lease table comes after the commit and
// outside that lock: see dropRetiredLease.
type taskStripes struct {
	seed maphash.Seed
	mu   [taskStripeCount]sync.Mutex
	// onWait, when set, runs before a caller waits: for a stripe, for the
	// in-flight mark of a task, for the delayed-move flag of a queue or for an
	// index entry that another commit removes. Tests use it to order two
	// changes of one task; production leaves it nil.
	onWait func()
}

func (s *taskStripes) noteWait() {
	if s.onWait != nil {
		s.onWait()
	}
}

func (s *taskStripes) of(id string) int {
	return int(maphash.String(s.seed, id) % taskStripeCount)
}

func (s *taskStripes) lock(stripe int) {
	if s.mu[stripe].TryLock() {
		return
	}
	s.noteWait()
	s.mu[stripe].Lock()
}

// lockTask takes the stripe of one task. The caller unlocks what it returns.
func (d *DB) lockTask(id string) *sync.Mutex {
	stripe := d.stripes.of(id)
	d.stripes.lock(stripe)
	return &d.stripes.mu[stripe]
}

// lockTasks takes the stripes of several tasks, always in the same order, so
// two callers with tasks in common never wait for each other.
func (d *DB) lockTasks(ids []string) heldStripes {
	held := make([]int, len(ids))
	for i, id := range ids {
		held[i] = d.stripes.of(id)
	}
	slices.Sort(held)
	held = slices.Compact(held)
	for _, stripe := range held {
		d.stripes.lock(stripe)
	}
	return heldStripes{stripes: &d.stripes, held: held}
}

// heldStripes are the stripes of several tasks.
type heldStripes struct {
	stripes *taskStripes
	held    []int
}

// Unlock gives all of them back.
func (h heldStripes) Unlock() {
	for _, stripe := range h.held {
		h.stripes.mu[stripe].Unlock()
	}
}
