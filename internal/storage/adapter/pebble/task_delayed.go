package pebble

import (
	"context"
	"errors"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/backoff"
	"github.com/osvaldoandrade/codeq/internal/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (r *TaskRepository) MoveDueDelayed(ctx context.Context, cmd domain.Command, limit int) (int, error) {
	return r.moveDueDelayedForTenant(ctx, cmd, limit, "")
}

func (r *TaskRepository) moveDueDelayedForTenant(ctx context.Context, cmd domain.Command, limit int, tenantID string) (int, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = defaultInspectLimit
	}
	// Fast path: if no delayed entries exist for this (cmd, tenant), skip
	// the Pebble iter entirely. Phase 0 profile showed this iter accounted
	// for ~27% of heap allocs because Claim invokes it on every call even
	// when there's nothing to move.
	counter := r.delayedCounter(cmd, tenantID)
	if counter.Load() == 0 {
		return 0, nil
	}
	// Single-flight concurrent sweeps for the same (cmd, tenant). Two
	// workers hitting this in parallel would otherwise read the same
	// delayed range, each write a new KeyPending for every id with a
	// fresh seq, and each publish a hint on the queue channel — so the
	// same task gets claimed twice. Only the second claim wins the
	// in-progress bit, but BOTH workers think they own it, and the
	// loser's Submit then fails with 409 not-in-progress once the
	// first worker finalizes the task. The CAS-flag pattern (vs a
	// mutex) means concurrent Claim callers don't block waiting for
	// the sweep — they fall through to the channel pop and pick up
	// the hints the winning sweeper publishes.
	flag := r.delayedMoveFlagFor(cmd, tenantID)
	if !flag.CompareAndSwap(0, 1) {
		return 0, nil
	}
	defer flag.Store(0)
	now := r.now()
	lower, upper := PrefixDelayedUpTo(cmd, tenantID, unixSeconds(now))
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return 0, err
	}
	defer it.Close()

	// Collect first; mutate after to avoid invalidating the iterator.
	type entry struct {
		delayedKey []byte
		id         string
	}
	batchEntries := make([]entry, 0, limit)
	for valid := it.First(); valid && len(batchEntries) < limit; valid = it.Next() {
		k := append([]byte(nil), it.Key()...)
		id, ok := ParseDelayedKey(k)
		if !ok {
			continue
		}
		batchEntries = append(batchEntries, entry{delayedKey: k, id: id})
	}
	if len(batchEntries) == 0 {
		r.zeroDelayedIfEmpty(cmd, tenantID)
		return 0, nil
	}

	b := r.db.Batch()
	defer b.Close()
	moved := 0
	// We need to publish each moved entry on the channel *after* commit
	// so consumers can't pick up an id whose pending key isn't durable yet.
	type publish struct {
		cmd      domain.Command
		tenantID string
		prio     int
		seq      uint64
		id       string
	}
	published := make([]publish, 0, len(batchEntries))
	movedIDs := make(map[string]struct{}, len(batchEntries))
	// Expired rows retire together in one batch before the move commits.
	var expired []*domain.Task
	expiredIDs := map[string]struct{}{}
	for _, e := range batchEntries {
		taskJSON, err := r.db.Get(KeyTask(e.id))
		if err != nil {
			// Ghost delayed entry — drop and keep going.
			_ = b.Delete(e.delayedKey, nil)
			continue
		}
		var t domain.Task
		if err := sonic.Unmarshal(taskJSON, &t); err != nil {
			_ = b.Delete(e.delayedKey, nil)
			continue
		}
		if err := r.db.checkTaskExpiry(&t); err != nil {
			if errors.Is(err, domain.ErrTaskExpired) {
				// A second delayed key of the same row goes with its purge.
				if _, dup := expiredIDs[e.id]; !dup {
					expiredIDs[e.id] = struct{}{}
					expired = append(expired, &t)
				}
				continue
			}
			return moved, err
		}
		// A stale delayed key must not move a task that no longer waits in
		// the delayed set. Lease-expiry repair runs from the reaper and the
		// claim path without a shared lock, so two requeues of one expired
		// lease can each leave a key with a different jittered score. Once
		// the first key moved the task, the second would reset a re-claimed
		// task to PENDING with no worker (its owner's result is then refused
		// as not-owner) or resurrect a completed one. Drop such a key only.
		if _, dup := movedIDs[e.id]; dup || !awaitsDelayedMove(&t) {
			if err := b.Delete(e.delayedKey, nil); err != nil {
				return moved, err
			}
			continue
		}
		movedIDs[e.id] = struct{}{}
		prio := normalizePriority(t.Priority)
		seq := r.db.NextSeq()
		t.Status = domain.StatusPending
		t.LastKnownLocation = domain.LocationPending
		t.WorkerID = ""
		t.LeaseUntil = ""
		t.UpdatedAt = now
		updated, _ := sonic.Marshal(&t)
		if err := b.Delete(e.delayedKey, nil); err != nil {
			return moved, err
		}
		if err := b.Set(KeyPending(cmd, t.TenantID, prio, seq, e.id), nil, nil); err != nil {
			return moved, err
		}
		if err := b.Set(KeyTask(e.id), updated, nil); err != nil {
			return moved, err
		}
		published = append(published, publish{cmd: cmd, tenantID: t.TenantID, prio: prio, seq: seq, id: e.id})
		moved++
	}
	retired, err := r.db.purgeAbsoluteRows(expired)
	if err != nil {
		return 0, err
	}
	kept := map[string]struct{}{}
	for i, task := range expired {
		if !retired[i] {
			kept[task.ID] = struct{}{}
		}
	}
	// A sweep that met only expired rows has nothing left to replicate.
	if !b.Empty() {
		if err := r.db.CommitBatch(b); err != nil {
			return 0, err
		}
	}
	// Every batchEntries item removed a key from the delayed bucket —
	// some via successful move (counted in `moved`), some via ghost
	// drop or retirement. Counter must track total deletions so it stays
	// in sync with the on-disk reality; a row that did not retire keeps
	// its delayed key.
	removed := 0
	for _, e := range batchEntries {
		if _, keep := kept[e.id]; !keep {
			removed++
		}
	}
	r.addDelayed(cmd, tenantID, -int64(removed))
	for _, p := range published {
		r.publishPending(p.cmd, p.tenantID, p.prio, p.seq, p.id)
	}
	return moved, nil
}

// awaitsDelayedMove reports whether a task body still waits in the delayed
// set: PENDING and located there. Every delayed-key writer (delayed
// enqueue, Nack, lease-expiry requeue) records LocationDelayed; a body
// without a location predates that field and keeps the original move.
func awaitsDelayedMove(t *domain.Task) bool {
	if t.Status != domain.StatusPending {
		return false
	}
	return t.LastKnownLocation == "" || t.LastKnownLocation == domain.LocationDelayed
}

func (r *TaskRepository) requeueExpired(ctx context.Context, cmd domain.Command, inspectLimit, maxAttemptsDefault int, tenantID string) (int, error) {
	if inspectLimit <= 0 {
		inspectLimit = defaultInspectLimit
	}
	lower, upper := PrefixInprog(cmd, tenantID)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return 0, err
	}
	defer it.Close()

	type entry struct {
		id     string
		inprog []byte
	}
	candidates := make([]entry, 0, inspectLimit)
	for valid := it.First(); valid && len(candidates) < inspectLimit; valid = it.Next() {
		k := append([]byte(nil), it.Key()...)
		// inprog/<id>
		idx := strings.LastIndexByte(string(k), '/')
		if idx < 0 || idx+1 >= len(k) {
			continue
		}
		candidates = append(candidates, entry{id: string(k[idx+1:]), inprog: k})
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	now := r.now()
	moved := 0
	for _, c := range candidates {
		// The lease table is process-local. After a leadership change it
		// can be empty while the replicated task body still carries
		// LeaseUntil. Adopt that timestamp. Deleting the in-progress
		// index here used to strand the task with no pending hint.
		e, ok := r.db.Leases.Get(c.id)
		if !ok {
			switch r.rememberDurableLease(c.id, now) {
			case durableLeaseLive:
				continue
			case durableLeaseMissing:
				_ = r.db.Delete(c.inprog)
				continue
			case durableLeaseExpired:
				// Fall through and Nack from the task body.
			}
		} else if e.untilU > now.Unix() {
			continue // still leased
		}

		// Lease expired — Nack into delayed with backoff so the existing
		// retry policy applies.
		taskJSON, err := r.db.Get(KeyTask(c.id))
		if err != nil {
			_ = r.db.Delete(c.inprog)
			continue
		}
		var t domain.Task
		if err := sonic.Unmarshal(taskJSON, &t); err != nil {
			_ = r.db.Delete(c.inprog)
			continue
		}
		metrics.LeaseExpiredTotal.WithLabelValues(string(cmd)).Inc()
		delaySeconds := backoff.Compute(r.backoffPolicy, r.backoffBaseSeconds, r.backoffMaxSeconds, t.Attempts, nil)
		// Re-use Nack to apply backoff/DLQ semantics — pass workerID="" so
		// the ownership check is skipped.
		if _, _, err := r.Nack(ctx, c.id, "", delaySeconds, maxAttemptsDefault, "LEASE_EXPIRED"); err != nil {
			msg := err.Error()
			if strings.Contains(msg, "not-in-progress") || strings.Contains(msg, "not-found") {
				_ = r.db.Delete(c.inprog)
				moved++
				continue
			}
			return moved, err
		}
		moved++
	}
	return moved, nil
}
