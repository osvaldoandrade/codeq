package pebble

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/backoff"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the ways a delivery ends without a result: its worker gives
// the task back, the server takes back a claim it could not deliver, or the
// lease runs out. Each of them passes the leader gate, takes the stripe of the
// task, reads it, decides with the rules of internal/core/task (ADR 0016) and
// commits one batch, in that order.

// Nack gives back a task that workerID of tenantID holds and whose run
// failed. The task waits for its next delivery. It is dead-lettered when this
// was the last one or the worker says that a retry is useless.
func (r *TaskRepository) Nack(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack, limits coretask.Limits) (coretask.Returned, error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return coretask.Returned{}, err
	}
	defer stripe.Unlock()
	switch {
	case nack.NotRetryable:
		return r.deadLetter(t, coretask.ReasonNotRetryable, nack.Reason)
	case coretask.AttemptsSpent(t, limits):
		return r.deadLetter(t, coretask.ReasonMaxAttempts, nack.Reason)
	}
	delay := nack.DelaySeconds
	if nack.Backoff {
		delay = r.backoffDelay(t)
	}
	return r.requeue(t, delay)
}

// Defer gives back a task that workerID of tenantID holds and did not run. The
// delivery is undone. A task without deferrals left is nacked instead: the
// delivery counts, and the last one dead-letters the task.
func (r *TaskRepository) Defer(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, limits coretask.Limits) (coretask.Returned, error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return coretask.Returned{}, err
	}
	defer stripe.Unlock()
	return r.deferHeld(t, delaySeconds, limits)
}

// Release is Defer, without a delay, for a claim that did not reach its
// worker. claimed is the task as the claim returned it, and only that delivery
// is undone: when it has ended meanwhile, the task may be in the hands of the
// same worker ID again, and Release fails with domain.ErrNotLeaseOwner.
//
// It runs after the request it was claimed for, when nothing else keeps the
// store open. A store that is closing refuses it with ErrClosed.
func (r *TaskRepository) Release(ctx context.Context, claimed *domain.Task, limits coretask.Limits) (coretask.Returned, error) {
	var returned coretask.Returned
	err := ErrClosed
	r.db.runOpen(func() { returned, err = r.releaseClaim(ctx, claimed, limits) })
	return returned, err
}

func (r *TaskRepository) releaseClaim(ctx context.Context, claimed *domain.Task, limits coretask.Limits) (coretask.Returned, error) {
	t, stripe, err := r.lockHeld(ctx, claimed.ID, claimed.WorkerID, claimed.TenantID)
	if err != nil {
		return coretask.Returned{}, err
	}
	defer stripe.Unlock()
	if !coretask.SameDelivery(t, claimed) {
		return coretask.Returned{}, domain.ErrNotLeaseOwner
	}
	return r.deferHeld(t, 0, limits)
}

// deferHeld gives back the task t, which is in progress and was not run.
func (r *TaskRepository) deferHeld(t *domain.Task, delaySeconds int, limits coretask.Limits) (coretask.Returned, error) {
	deferred := coretask.UndoDelivery(t, limits)
	if !deferred && coretask.AttemptsSpent(t, limits) {
		return r.deadLetter(t, coretask.ReasonMaxDeferrals, "")
	}
	returned, err := r.requeue(t, delaySeconds)
	if err == nil && deferred {
		returned.Deferred = true
		metrics.TaskDeferredTotal.WithLabelValues(string(t.Command)).Inc()
	}
	return returned, err
}

// repairLease ends the delivery behind an in-progress entry if the lease in the
// task has run out, and reports whether it did. It is how the claim path finds
// expired leases; the reaper has endExpiredLease. The caller has found no
// running lease in the lease table, but that is a copy and can be behind the
// task.
func (r *TaskRepository) repairLease(ctx context.Context, id string, entry []byte, limits coretask.Limits) (bool, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return false, err
	}
	returned, err := r.endLeaseBehind(id, entry, limits)
	if returned.DeadLettered {
		r.leaseDeadLetter.report(ctx, returned.Task)
	}
	return returned.Task != nil, err
}

// endLeaseBehind is repairLease under the stripe of the task. It returns no
// task when there was no lease to end.
func (r *TaskRepository) endLeaseBehind(id string, entry []byte, limits coretask.Limits) (coretask.Returned, error) {
	stripe := r.db.lockTask(id)
	defer stripe.Unlock()
	t, err := r.db.leasedTask(id)
	if err != nil {
		return coretask.Returned{}, err
	}
	if t == nil {
		// The scan that found the entry is older than the task, or a release
		// before v0.6.0 left the entry behind.
		return coretask.Returned{}, r.dropEntry(entry)
	}
	if until, leased := storedLeaseEnd(t); leased && until > r.now().Unix() {
		r.leases.Set(id, t.WorkerID, t.Command, t.TenantID, until)
		return coretask.Returned{}, nil
	}
	metrics.LeaseExpiredTotal.WithLabelValues(string(t.Command)).Inc()
	if coretask.AttemptsSpent(t, limits) {
		return r.deadLetter(t, coretask.ReasonLeaseExpired, "")
	}
	return r.requeue(t, r.backoffDelay(t))
}

// backoffDelay is the delay the configured policy gives t before its next
// delivery.
func (r *TaskRepository) backoffDelay(t *domain.Task) int {
	return backoff.Compute(r.backoffPolicy, r.backoffBaseSeconds, r.backoffMaxSeconds, t.Attempts, nil)
}

// deadLetter ends the task t, which is in progress, as failed. reason is one of
// the reasons of internal/core/task; detail, what the worker said, is the error
// of the task when there is any.
func (r *TaskRepository) deadLetter(t *domain.Task, reason, detail string) (coretask.Returned, error) {
	now := r.now()
	b := r.db.Batch()
	defer b.Close()
	if err := stageDeadLetter(b, t, cmp.Or(detail, reason), now); err != nil {
		return coretask.Returned{}, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return coretask.Returned{}, err
	}
	r.leases.Delete(t.ID)
	metrics.TaskCompletedTotal.WithLabelValues(string(t.Command), string(t.Status), reason).Inc()
	if d := now.Sub(t.CreatedAt).Seconds(); d >= 0 {
		metrics.TaskProcessingLatencySeconds.WithLabelValues(string(t.Command), string(t.Status)).Observe(d)
	}
	return coretask.Returned{Task: t, DeadLettered: true}, nil
}

// requeue puts the task t, which is in progress, back in line. Without a
// delay it is claimable as soon as this commit lands, which is what the
// workers' protocol promises for a delay of 0.
func (r *TaskRepository) requeue(t *domain.Task, delaySeconds int) (coretask.Returned, error) {
	b := r.db.Batch()
	defer b.Close()
	now := r.now()
	var announce func()
	var err error
	if delaySeconds > 0 {
		err = stageDelayed(b, t, now.Add(time.Duration(delaySeconds)*time.Second), now)
		announce = func() { r.NoteDelayed(t.Command, t.TenantID) }
	} else {
		delaySeconds = 0
		prio, seq := coretask.NormalizePriority(t.Priority), r.db.NextSeq()
		err = stageReady(b, t, prio, seq, now)
		announce = func() { r.publishPending(t.Command, t.TenantID, prio, seq, t.ID) }
	}
	if err != nil {
		return coretask.Returned{}, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return coretask.Returned{}, err
	}
	r.leases.Delete(t.ID)
	announce()
	return coretask.Returned{Task: t, DelaySeconds: delaySeconds}, nil
}

// stageReady adds to b the move of t, which is in progress, to the tail of
// the ready bucket of its priority.
func stageReady(b *pebbledb.Batch, t *domain.Task, prio int, seq uint64, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationPending, ""
	return stageLeaseEnd(b, t, KeyPending(t.Command, t.TenantID, prio, seq, t.ID), now)
}

// stageDelayed adds to b the move of t, which is in progress, to the delayed
// set until visibleAt.
func stageDelayed(b *pebbledb.Batch, t *domain.Task, visibleAt, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationDelayed, ""
	return stageLeaseEnd(b, t, KeyDelayed(t.Command, t.TenantID, unixSeconds(visibleAt), t.ID), now)
}

// stageDeadLetter adds to b the move of t, which is in progress, to the
// dead-letter queue, failed with failure as its error. Every transition to
// FAILED is staged here, whatever caused it, so every failed task can be
// listed and requeued (ADR 0016).
func stageDeadLetter(b *pebbledb.Batch, t *domain.Task, failure string, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusFailed, domain.LocationDLQ, failure
	return stageLeaseEnd(b, t, KeyDLQ(t.Command, t.TenantID, t.ID), now)
}

// stageLeaseEnd adds to b the body of t without its worker, and entry in
// place of its in-progress entry. The lease itself is in memory: the caller
// drops it once b is committed, so a failed commit keeps it.
func stageLeaseEnd(b *pebbledb.Batch, t *domain.Task, entry []byte, now time.Time) error {
	t.WorkerID, t.LeaseUntil, t.UpdatedAt = "", "", now
	body, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}
	return errors.Join(
		b.Delete(KeyInprog(t.Command, t.TenantID, t.ID), nil),
		b.Set(entry, nil, nil),
		b.Set(KeyTask(t.ID), body, nil),
	)
}
