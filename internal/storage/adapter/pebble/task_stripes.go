package pebble

import "sync"

// lockTask takes the stripe of one task. The caller unlocks what it returns.
//
// Stripes make the changes of one task happen one after the other (ADR
// 0028). Whoever changes a stored task, or an index entry, the lease or the
// callback of one, from what it read holds the stripe of the task from that read
// until the change is committed. Without it two of them can read the same state,
// and the second one to commit undoes the first although that was acknowledged
// (#818).
//
// The order is always the same:
//
//  1. The leader gate. It can wait for a Raft barrier, which must not happen
//     inside a stripe.
//  2. The stripes of all the tasks of the change, in one call. Nobody takes a
//     stripe while holding another.
//  3. The read, which decides. What was read before the stripe was taken only
//     says where to look. Retention has another proof (dropOverdue).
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
func (d *DB) lockTask(id string) *sync.Mutex {
	stripe := d.stripes.of(id)
	d.stripes.lock(stripe)
	return &d.stripes.mu[stripe]
}

// lockTasks takes the stripes of several tasks.
func (d *DB) lockTasks(ids []string) heldStripes { return d.stripes.lockAll(ids) }
