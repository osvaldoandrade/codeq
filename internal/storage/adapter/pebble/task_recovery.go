package pebble

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// recoverQueues scans every pending key under codeq/q/.../pending/* at
// startup (and on each leadership rebuild) and re-seeds the matching hint
// queue. Without this, IDs that were durably enqueued before a restart would
// never be claimed (the queue would stay empty until new producers pushed).
//
// A queue reaching hintCap is seeded with its oldest hintCap keys and marked
// overflowed, as a publish refused at the cap marks it; claims refill it in
// key order as it drains. Linear in the number of pending keys.
func (r *TaskRepository) recoverQueues() error {
	err := r.db.eachEntry(domain.QueueStateReady, func(entry queuekey.Entry) {
		// Every committed seq raises the counter, the keys the cap refuses
		// included: a new leader that enqueued nothing yet must number its
		// next task after the whole backlog, or FIFO inverts after failover.
		r.db.RaiseSeq(entry.Order)
		// A refused hint keeps its pending key in Pebble and leaves the
		// queue overflowed; a claim refills it once the queue drains.
		r.sendHintLocked(domain.Command(entry.Command), string(entry.Tenant), entry.Priority, entry.Order, string(entry.ID))
	})
	if err != nil {
		return err
	}
	if n := len(r.overflow); n > 0 {
		slog.Warn("codeq: pending tasks exceed the hint queue cap; claims refill the queues from storage in order",
			"event", "codeq_hint_queue_overflow", "queues", n, "cap", r.hintCap)
	}
	return nil
}

// recoverDelayedCounts seeds the delayed-entry counter map by walking
// every delayed key once at startup. Parses the (cmd, tenant) tuple out
// of each key and bumps the matching counter. Without this, a restart
// would zero the counters and Claim's fast-path skip would let real
// delayed tasks sit indefinitely until a new Nack or Enqueue bumped
// the counter back above zero.
func (r *TaskRepository) recoverDelayedCounts() error {
	return r.db.eachEntry(domain.QueueStateDelayed, func(entry queuekey.Entry) {
		r.delayedCounter(domain.Command(entry.Command), string(entry.Tenant)).Add(1)
	})
}

// encodeLease / parseLease / KeyLease retired in Phase 6 / M2 — lease
// state lives in db.Leases (in-memory). See lease_table.go.
