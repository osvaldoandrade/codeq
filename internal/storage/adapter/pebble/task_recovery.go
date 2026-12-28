package pebble

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// recoverQueues scans every pending key under codeq/q/.../pending/* at
// startup (and on each leadership rebuild) and re-seeds the matching hint
// queue. Without this, IDs that were durably enqueued before a restart would
// never be claimed (the queue would stay empty until new producers pushed).
// It calls count with every pending key, every delayed one and every dead letter.
//
// A delayed task of an ordered queue gets its hold on its concurrency key back,
// and no new task may get the sequence it comes back with.
//
// A queue reaching hintCap is seeded with its oldest hintCap keys and marked
// overflowed, as a publish refused at the cap marks it; claims refill it in
// key order as it drains. Linear in the number of pending keys.
func (r *TaskRepository) recoverQueues(count func(entry queuekey.Entry)) error {
	err := r.db.eachEntry(func(entry queuekey.Entry, value []byte) {
		count(entry)
		// Every committed seq raises the counter, the keys the cap refuses
		// included: a new leader that enqueued nothing yet must number its
		// next task after the whole backlog, or FIFO inverts after failover.
		r.db.RaiseSeq(entry.Order)
		// A refused hint keeps its pending key in Pebble and leaves the
		// queue overflowed; a claim refills it once the queue drains.
		b := bucketRef{cmd: domain.Command(entry.Command), tenantID: string(entry.Tenant), prio: entry.Priority}
		if note := readNote(value); note.key != "" {
			r.sendKeyedLocked(b, pendingHint{seq: entry.Order, id: string(entry.ID)}, hintKey{name: note.key, limit: note.limit})
			return
		}
		r.sendHintLocked(b.cmd, b.tenantID, b.prio, entry.Order, string(entry.ID))
	}, domain.QueueStateReady)
	if err != nil {
		return err
	}
	if n := len(r.overflow); n > 0 {
		slog.Warn("codeq: pending tasks exceed the hint queue cap; claims refill the queues from storage in order",
			"event", "codeq_hint_queue_overflow", "queues", n, "cap", r.hintCap)
	}
	return r.db.eachEntry(func(entry queuekey.Entry, value []byte) {
		count(entry)
		note := readNote(value) // a dead letter has none
		r.db.RaiseSeq(note.seq)
		if note.held {
			r.leases.recoverHold(string(entry.ID), keyRef{queue: refOf(domain.Command(entry.Command), string(entry.Tenant)), name: note.key})
		}
	}, domain.QueueStateDelayed, domain.QueueStateDLQ)
}

// learnSpelling tells the metrics how the producer of a task spells its command,
// unless they know one. The keys of the store have the command in lower case, and so
// would the metrics of a queue that nobody has used since the process started.
func (d *DB) learnSpelling(entry queuekey.Entry) {
	if _, known := metrics.CommandOf(string(entry.Command)); known {
		return
	}
	body, err := d.Get(KeyTask(string(entry.ID)))
	if err != nil {
		return
	}
	if task, ok := decodeTask(body); ok {
		metrics.Command(task.Command)
	}
}

// encodeLease / parseLease / KeyLease retired in Phase 6 / M2 — lease
// state lives in db.Leases (in-memory). See lease_table.go.
