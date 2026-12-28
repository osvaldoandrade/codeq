package pebble

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the ways a delivery ends without a result: its worker gives
// the task back, the server takes back a claim it could not deliver, or the
// lease runs out. Each of them passes the leader gate, takes the stripe of the
// task, reads it, decides with the rules of internal/core/task (ADR 0016) and
// commits one batch, in that order. Each of them ends a task that somebody has
// asked to cancel (ADR 0019).

// Nack gives back a task that workerID of tenantID holds and whose run
// failed. The task waits for its next delivery. It is dead-lettered when this
// was the last one or the worker says that a retry is useless.
func (r *TaskRepository) Nack(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack, limits coretask.Limits) (returned coretask.Returned, err error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return coretask.Returned{}, err
	}
	defer stripe.Unlock()
	// Whichever way the task goes back, it does so with a commit.
	defer r.db.storedUnless(ctx, &err)
	ended := coretask.EndAttempt(t, domain.AttemptNacked, nack.Reason)
	switch {
	case coretask.CancelRequested(t):
		return r.cancelReturned(t, nack.Reason)
	case nack.NotRetryable:
		return r.deadLetter(t, coretask.ReasonNotRetryable, nack.Reason, ended)
	case coretask.AttemptsSpent(t, limits):
		return r.deadLetter(t, coretask.ReasonMaxAttempts, nack.Reason, ended)
	}
	delay := nack.DelaySeconds
	if nack.Backoff {
		if delay, err = r.backoffDelay(t); err != nil {
			return coretask.Returned{}, err
		}
	}
	return r.requeue(t, delay, ended)
}

// Defer gives back a task that workerID of tenantID holds and did not run. The
// delivery is undone. A task without deferrals left is nacked instead: the
// delivery counts, and the last one dead-letters the task.
func (r *TaskRepository) Defer(ctx context.Context, taskID, workerID, tenantID string, deferral coretask.Deferral, limits coretask.Limits) (returned coretask.Returned, err error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return coretask.Returned{}, err
	}
	defer stripe.Unlock()
	defer r.db.storedUnless(ctx, &err)
	return r.deferHeld(t, deferral, limits)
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
	return r.deferHeld(t, coretask.Deferral{Reason: coretask.ReasonUndelivered}, limits)
}

// deferHeld gives back the task t, which is in progress and was not run.
func (r *TaskRepository) deferHeld(t *domain.Task, deferral coretask.Deferral, limits coretask.Limits) (coretask.Returned, error) {
	if coretask.CancelRequested(t) {
		return r.cancelReturned(t, deferral.Reason)
	}
	ended := coretask.EndAttempt(t, deferral.Outcome(), deferral.Reason)
	deferred := coretask.UndoDelivery(t, limits)
	if !deferred && coretask.AttemptsSpent(t, limits) {
		return r.deadLetter(t, coretask.ReasonMaxDeferrals, "", ended)
	}
	returned, err := r.requeue(t, deferral.DelaySeconds, ended)
	if err == nil && deferred {
		returned.Deferred = true
		metrics.TaskDeferredTotal.WithLabelValues(metrics.Command(t.Command)).Inc()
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
	if (returned.DeadLettered || returned.Cancelled) && !returned.CallbackStored {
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
	if errors.Is(err, domain.ErrTaskExpired) {
		// Its retirement takes the entry along with the task and the lease. Until
		// then the index and the lease table both say that it is in progress.
		return coretask.Returned{}, nil
	}
	if err != nil {
		return coretask.Returned{}, err
	}
	if t == nil {
		// The scan that found the entry is older than the task, or a release
		// before v0.6.0 left the entry behind.
		return coretask.Returned{}, r.dropEntry(entry)
	}
	if until, leased := storedLeaseEnd(t); leased && until > r.now().Unix() {
		r.leases.restore(t, until)
		r.db.dropRetiredLease(t)
		return coretask.Returned{}, nil
	}
	metrics.LeaseExpiredTotal.WithLabelValues(metrics.Command(t.Command)).Inc()
	ended := coretask.EndAttempt(t, domain.AttemptLeaseExpired, "")
	switch {
	case coretask.CancelRequested(t):
		return r.cancelReturned(t, "")
	case coretask.AttemptsSpent(t, limits):
		return r.deadLetter(t, coretask.ReasonLeaseExpired, "", ended)
	}
	delay, err := r.backoffDelay(t)
	if err != nil {
		return coretask.Returned{}, err
	}
	return r.requeue(t, delay, ended)
}

// cancelReturned ends the task t, which is in progress and came back after
// somebody had asked to cancel it. why is the reason it came back, for the
// attempt log.
func (r *TaskRepository) cancelReturned(t *domain.Task, why string) (coretask.Returned, error) {
	stored, err := r.db.endRequested(t, why, r.now())
	if err != nil {
		return coretask.Returned{}, err
	}
	return coretask.Returned{Task: t, Cancelled: true, CallbackStored: stored}, nil
}

// backoffDelay is how many seconds t waits for its next delivery when the
// server chooses.
func (r *TaskRepository) backoffDelay(t *domain.Task) (int, error) {
	return r.db.retryDelay(t, queuetopic.Retry{Policy: r.backoffPolicy, BaseSeconds: r.backoffBaseSeconds, MaxSeconds: r.backoffMaxSeconds})
}

// deadLetter ends the task t, which is in progress, as failed. reason is one of
// the reasons of internal/core/task; detail, what the worker said, is the error
// of the task when there is any. ended is the delivery that ends with it.
func (r *TaskRepository) deadLetter(t *domain.Task, reason, detail string, ended domain.Attempt) (coretask.Returned, error) {
	now := r.now()
	b := r.db.Batch()
	defer b.Close()
	added, err := r.db.stageFinish(b, t, ending{status: domain.StatusFailed, failure: cmp.Or(detail, reason), reason: reason, attempt: ended}, now)
	if err != nil {
		return coretask.Returned{}, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return coretask.Returned{}, err
	}
	r.leases.Delete(t.ID)
	r.db.announce(added)
	metrics.TaskCompletedTotal.WithLabelValues(metrics.Command(t.Command), string(t.Status), reason).Inc()
	if d := now.Sub(t.CreatedAt).Seconds(); d >= 0 {
		metrics.TaskProcessingLatencySeconds.WithLabelValues(metrics.Command(t.Command), string(t.Status)).Observe(d)
	}
	return coretask.Returned{Task: t, DeadLettered: true, CallbackStored: added.owed != nil}, nil
}

// requeue puts the task t, which is in progress, back in line. Without a
// delay it is claimable as soon as this commit lands, which is what the
// workers' protocol promises for a delay of 0. ended is the delivery that ends
// with it.
//
// The task goes to the end of its queue. If the queue is ordered and the task has
// a concurrency key, it goes back to its place in the line of the key.
func (r *TaskRepository) requeue(t *domain.Task, delaySeconds int, ended domain.Attempt) (coretask.Returned, error) {
	back, err := r.db.comebackOf(t)
	if err != nil {
		return coretask.Returned{}, err
	}
	b := r.db.Batch()
	defer b.Close()
	now := r.now()
	var announce func()
	if delaySeconds > 0 {
		err = r.db.stageDelayed(b, t, now.Add(time.Duration(delaySeconds)*time.Second), back, ended, now)
		announce = func() {
			r.db.endDelivery(t, back)
			r.NoteDelayed(t.Command, t.TenantID)
		}
	} else {
		delaySeconds = 0
		seq := back.seq
		if !back.inOrder {
			seq = r.db.NextSeq()
		}
		err = r.db.stageReady(b, t, seq, ended, now)
		announce = func() { r.publishReturned(t, seq, back.inOrder) }
	}
	if err != nil {
		return coretask.Returned{}, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return coretask.Returned{}, err
	}
	announce()
	return coretask.Returned{Task: t, DelaySeconds: delaySeconds}, nil
}

// publishReturned drops the lease of t, which is ready again with the sequence
// seq, and makes the task claimable. In an ordered line it takes its place before
// its lease makes room for the next task of the key.
func (r *TaskRepository) publishReturned(t *domain.Task, seq uint64, inOrder bool) {
	if !inOrder {
		r.leases.Delete(t.ID)
		r.publish(t, seq)
		return
	}
	r.rejoin(t, seq)
	r.leases.Delete(t.ID)
	r.db.NoteQueueActivity(t.Command, t.TenantID)
}
