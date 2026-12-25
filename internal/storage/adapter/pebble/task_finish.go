package pebble

import (
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds what is written when an attempt ends, when a task finishes
// and when a finished task goes.
//
// A finished task has an entry in the finished index of its queue,
// done/<finished_unix_be8>/<id> with the status as its value (ADR 0020). The
// batch that finishes the task writes the entry, and the batch that takes the
// task out of its finished state, or removes it, deletes the entry. FinishedAt
// in the body says that there is one and names its key. Tasks that finished
// before the cluster kept the index have neither.

// SetFinishedIndex sets how the store asks whether the cluster keeps the
// finished index and the attempt logs, which releases before v0.7.0 do not
// know. Nil means that it does. An error means that it does not yet: tasks are
// stored as those releases store them, and a listing of finished tasks fails
// with the error. The question is asked for every change of a task, so it has
// to be cheap; the answer may turn to nil at any time, and never back. Call it
// before repositories start.
func (d *DB) SetFinishedIndex(available func() error) { d.finishedIndex = available }

// finishedIndexAvailable returns why the cluster does not keep the finished
// index, or nil.
func (d *DB) finishedIndexAvailable() error {
	if d.finishedIndex == nil {
		return domain.ErrFeatureUnavailable
	}
	return d.finishedIndex()
}

func (d *DB) keepsFinished() bool { return d.finishedIndexAvailable() == nil }

// noteClaim records on t, which is claimed at the given time, what the log of
// the attempt will need when it ends.
func (d *DB) noteClaim(t *domain.Task, at time.Time) {
	if d.keepsFinished() {
		t.ClaimedAt = &at
	}
}

// stageFinish adds to b the end of the task t, whose last attempt was ended:
// its status, with failure as its error. Nothing else gives a task a finished
// status, whatever ended it: a result, a nack, a cancel, the reaper or the lease
// repair of a claim. So every finished task can be listed, and every failed one,
// and no other, is dead-lettered and can be requeued (ADR 0016). ended is the
// zero Attempt for a task that ends while it waits; the caller removes its entry
// from the queue.
//
// A failed task can lead to a new one for the dead-letter topic of its queue.
// The caller passes the route to announceRoute once b is committed.
func (d *DB) stageFinish(b *pebbledb.Batch, t *domain.Task, status domain.TaskStatus, failure string, ended domain.Attempt, now time.Time) (deadLetterRoute, error) {
	t.Status, t.LastKnownLocation, t.Error = status, domain.LocationNone, failure
	var route deadLetterRoute
	var entries error
	if status == domain.StatusFailed {
		t.LastKnownLocation = domain.LocationDLQ
		if route, entries = d.stageRoute(b, t, now); entries != nil {
			return deadLetterRoute{}, entries
		}
		entries = b.Set(KeyDLQ(t.Command, t.TenantID, t.ID), nil, nil)
	}
	if d.keepsFinished() {
		t.FinishedAt = &now
		entries = errors.Join(entries, b.Set(doneKey(t), []byte(status), nil))
	}
	return route, errors.Join(entries, d.stageAttemptEnd(b, t, ended, now))
}

// stageReady adds to b the move of t, which is in progress, to the tail of
// the ready bucket of its priority.
func (d *DB) stageReady(b *pebbledb.Batch, t *domain.Task, prio int, seq uint64, ended domain.Attempt, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationPending, ""
	return errors.Join(
		b.Set(KeyPending(t.Command, t.TenantID, prio, seq, t.ID), nil, nil),
		d.stageAttemptEnd(b, t, ended, now),
	)
}

// stageDelayed adds to b the move of t, which is in progress, to the delayed
// set until visibleAt.
func (d *DB) stageDelayed(b *pebbledb.Batch, t *domain.Task, visibleAt time.Time, ended domain.Attempt, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationDelayed, ""
	return errors.Join(
		b.Set(KeyDelayed(t.Command, t.TenantID, unixSeconds(visibleAt), t.ID), nil, nil),
		d.stageAttemptEnd(b, t, ended, now),
	)
}

// stageAttemptEnd adds to b the body of t without its worker and with ended in
// its log, and removes its in-progress entry. The lease itself is in memory:
// the caller drops it once b is committed, so a failed commit keeps it.
func (d *DB) stageAttemptEnd(b *pebbledb.Batch, t *domain.Task, ended domain.Attempt, now time.Time) error {
	if d.keepsFinished() {
		coretask.LogAttempt(t, ended, now)
	}
	t.WorkerID, t.LeaseUntil, t.ClaimedAt, t.UpdatedAt = "", "", nil, now
	body, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}
	return errors.Join(
		b.Delete(KeyInprog(t.Command, t.TenantID, t.ID), nil),
		b.Set(KeyTask(t.ID), body, nil),
	)
}

// doneKey is the key of the entry of t, which has a FinishedAt, in the finished
// index.
func doneKey(t *domain.Task) []byte {
	return KeyDone(t.Command, t.TenantID, unixSeconds(*t.FinishedAt), t.ID)
}

// stageUnlist adds to b the removal of the entry of t from the finished index,
// if it has one.
func stageUnlist(b *pebbledb.Batch, t *domain.Task) error {
	if t.FinishedAt == nil {
		return nil
	}
	return b.Delete(doneKey(t), nil)
}

// stageRemoval adds to b the removal of the finished task t with everything
// that belongs to it. A result that stayed would be handed to a later task that
// takes the ID (ADR 0008). An index entry that stayed would point at nothing,
// and the dead-letter count would include it for good.
func stageRemoval(b *pebbledb.Batch, t *domain.Task) error {
	return errors.Join(
		b.Delete(KeyTask(t.ID), nil),
		b.Delete(KeyResult(t.ID), nil),
		stageUnlist(b, t),
		dropDeadLetterEntry(b, t),
	)
}
