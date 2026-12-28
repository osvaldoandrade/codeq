package pebble

import (
	"context"
	"errors"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds how a task is cancelled (ADR 0019): at once while it waits,
// and by the end of its delivery once somebody has asked for it while a worker
// held the task. The third way, a result with the status CANCELLED, is in
// ResultRepository.FinishMany.

// CancelTask ends a waiting task as CANCELLED, or records the request on a task
// that a worker holds. A task that is cancelled already, or has a request, comes
// back as it is. One that completed or failed is domain.ErrTaskAlreadyFinished.
//
// The task is reserved like in DeleteTask, so no claim takes it meanwhile: it is
// cancelled while it waits, or the claim has it and the worker is told.
func (r *TaskRepository) CancelTask(ctx context.Context, c coretask.Cancel) (coretask.Cancelled, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return coretask.Cancelled{}, err
	}
	if err := r.reserve(ctx, c.TaskID); err != nil {
		return coretask.Cancelled{}, err
	}
	defer r.release(c.TaskID)
	for {
		cancelled, err := r.cancelReserved(ctx, c)
		if !errors.Is(err, errTaskMovedOn) {
			return cancelled, err
		}
	}
}

// errTaskMovedOn says that a task is not where it was seen a moment before, so
// what was found out about that place is worth nothing.
var errTaskMovedOn = errors.New("the task moved on")

// cancelReserved cancels a reserved task. The queue entry of a waiting task is
// found by a scan of its bucket, which can be long, so the scan comes before the
// locks: a delayed move, or a stranger on the same stripe, would wait for it.
// What it finds holds as long as the task waits in the same place, because only a
// claim could make a reserved task leave it and come back. It fails with
// errTaskMovedOn when the task does not: its delay is over, or its worker has
// given it back. No task can do that more than twice in a row.
func (r *TaskRepository) cancelReserved(ctx context.Context, c coretask.Cancel) (coretask.Cancelled, error) {
	seen, err := r.taskToCancel(ctx, c)
	if err != nil {
		return coretask.Cancelled{}, err
	}
	entry, err := r.entryToCancel(seen)
	if err != nil {
		return coretask.Cancelled{}, err
	}
	if coretask.AwaitsDelayedMove(seen) {
		// The sweep must not be on its way with the entry of this task.
		unlockDelayed, err := r.lockDelayed(ctx, seen.Command, seen.TenantID)
		if err != nil {
			return coretask.Cancelled{}, err
		}
		defer unlockDelayed()
	}
	stripe := r.db.lockTask(c.TaskID)
	defer stripe.Unlock()
	t, err := r.taskToCancel(ctx, c)
	if err != nil {
		return coretask.Cancelled{}, err
	}
	if t.Status != seen.Status || t.LastKnownLocation != seen.LastKnownLocation {
		return coretask.Cancelled{}, errTaskMovedOn
	}
	audit.FromContext(ctx).Text(audit.DetailStatus, string(t.Status))
	if t.Status == domain.StatusPending {
		return r.cancelWaiting(ctx, t, entry, c.Reason)
	}
	return r.requestCancel(ctx, t, c.Reason)
}

// taskToCancel reads the task that c names.
func (r *TaskRepository) taskToCancel(ctx context.Context, c coretask.Cancel) (*domain.Task, error) {
	t, err := r.Get(ctx, c.TaskID)
	if err != nil {
		return nil, err
	}
	if !c.Names(t) {
		return nil, domain.ErrTaskNotFound
	}
	return t, nil
}

// entryToCancel is waitingEntry for a task that is about to be cancelled. The
// store knows every key of a task with an absolute deadline, so nobody has to
// look for them.
func (r *TaskRepository) entryToCancel(t *domain.Task) ([]byte, error) {
	if t.ExpiresAt != nil {
		return nil, nil
	}
	return r.waitingEntry(t)
}

// cancelWaiting ends the task t, which waits at entry, as CANCELLED. The caller
// holds what keeps it there.
func (r *TaskRepository) cancelWaiting(ctx context.Context, t *domain.Task, entry []byte, reason string) (coretask.Cancelled, error) {
	waited := *t
	leave := func(b *pebbledb.Batch) error { return errors.Join(r.releaseDedupe(b, &waited), stageDequeue(b, entry)) }
	stored, err := r.db.endCancelled(ctx, t, reason, "", r.now(), leave)
	if err != nil {
		if errors.Is(err, domain.ErrTaskNotInProgress) {
			// The deadline has retired the row since it was read, and somebody
			// has created another task with its ID.
			err = domain.ErrTaskNotFound
		}
		return coretask.Cancelled{}, err
	}
	if entry != nil || t.ExpiresAt != nil {
		r.noteLeft(&waited)
	}
	metrics.TaskCancelledTotal.WithLabelValues(metrics.Command(t.Command), coretask.PhaseWaiting).Inc()
	return coretask.Cancelled{Task: t, Ended: true, CallbackStored: stored}, nil
}

// requestCancel records on the task t, if a worker holds it, that somebody has
// asked to cancel it. The lease stays as it is. A task that has a request keeps
// it, with its reason, and so does one that is cancelled.
func (r *TaskRepository) requestCancel(ctx context.Context, t *domain.Task, reason string) (coretask.Cancelled, error) {
	if err := coretask.AlreadyFinished(t); err != nil {
		return coretask.Cancelled{}, err
	}
	if t.Status == domain.StatusInProgress && !coretask.CancelRequested(t) {
		now := r.now()
		coretask.RequestCancel(t, reason, now)
		t.UpdatedAt = now
		if err := r.db.rewriteTask(ctx, t); err != nil {
			return coretask.Cancelled{}, err
		}
	} else {
		audit.FromContext(ctx).Unchanged()
	}
	return coretask.Cancelled{Task: t}, nil
}

// endRequested ends the task t, which is in progress, as CANCELLED: its worker
// gave it back, or its lease ran out, after somebody had asked to cancel it. It
// stands in for whatever would have become of the task otherwise. why is what
// the worker said, if it did. The caller holds the stripe of the task. It returns
// what endCancelled does. No administrator acts here: when one asked for the
// cancel, the audit record came with the request.
func (d *DB) endRequested(t *domain.Task, why string, now time.Time) (bool, error) {
	stored, err := d.endCancelled(context.Background(), t, t.CancelReason, why, now, nil)
	if err != nil {
		return false, err
	}
	metrics.TaskCancelledTotal.WithLabelValues(metrics.Command(t.Command), coretask.PhaseInProgress).Inc()
	return stored, nil
}

// endCancelled ends the task t as CANCELLED, with reason as its error, in one
// commit, to which also adds what else has to change. The task has a result that
// says so and is retained like any finished task. One with an absolute deadline
// leaves nothing behind, as after an acknowledgement (ADR 0012); every key of
// it goes. Either way t shows in the end what became of the task. The delivery
// in hand is logged with why, or with reason if nobody said why it ended. When
// ctx is the request of an administrator, its audit record is in the commit. The
// answer says whether the commit stored a callback for the task.
func (d *DB) endCancelled(ctx context.Context, t *domain.Task, reason, why string, now time.Time, also func(*pebbledb.Batch) error) (stored bool, err error) {
	cancel := coretask.Submission{Result: coretask.CancelledResult(t.ID, reason, now)}
	if t.ExpiresAt != nil {
		if stored, err = d.retireCompletedAbsolute(ctx, t, cancel); err != nil {
			return false, err
		}
		t.Status, t.LastKnownLocation, t.Error = domain.StatusCancelled, domain.LocationNone, reason
		t.WorkerID, t.LeaseUntil, t.ClaimedAt, t.UpdatedAt = "", "", nil, now
	} else if stored, err = d.commitCancelled(ctx, t, cancel, why, now, also); err != nil {
		return false, err
	}
	metrics.TaskCompletedTotal.WithLabelValues(metrics.Command(t.Command), string(t.Status), "").Inc()
	return stored, nil
}

func (d *DB) commitCancelled(ctx context.Context, t *domain.Task, cancel coretask.Submission, why string, now time.Time, also func(*pebbledb.Batch) error) (bool, error) {
	b := d.Batch()
	defer b.Close()
	added, err := d.stageCompletion(b, t, cancel, why, now)
	if err == nil && also != nil {
		err = also(b)
	}
	if err == nil {
		err = d.commitAudited(ctx, b)
	}
	if err != nil {
		return false, err
	}
	d.Leases.Delete(t.ID)
	d.announce(added)
	return added.owed != nil, nil
}
