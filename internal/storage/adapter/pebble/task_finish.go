package pebble

import (
	"cmp"
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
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

// ending is how a task ends.
type ending struct {
	status domain.TaskStatus
	// failure is the error of the task. reason is why it has failed, as one of
	// the reasons of internal/core/task, and empty for a task that has not.
	failure, reason string
	// attempt is the delivery that ends with the task. It is the zero Attempt
	// for a task that ends while it waits.
	attempt domain.Attempt
	// submission is the result the task ends with. It has no status when there
	// is none.
	submission coretask.Submission
}

// endingBy is how the task t ends with the result s, which its worker submitted
// or which says that the task was cancelled. The attempt log has the delivery with
// why as its error, or with the error of the result if why is empty.
func endingBy(t *domain.Task, s coretask.Submission, why string) ending {
	s.Result = coretask.SettledResult(t, s.Result)
	end := ending{
		status: s.Result.Status, failure: s.Result.Error, submission: s,
		attempt: coretask.EndAttempt(t, coretask.OutcomeOf(s.Result.Status), cmp.Or(why, s.Result.Error)),
	}
	if end.status == domain.StatusFailed {
		end.reason = coretask.ReasonFailedResult
	}
	return end
}

// followUp is what the batch that ends a task adds besides that: a task for a
// dead-letter topic, and the callback for whoever wants to hear of the end.
type followUp struct {
	route deadLetterRoute
	// owed is nil when there is no callback in the outbox.
	owed *callback.Delivery
}

// announce tells the rest of the node of what ended tasks have added, once that is
// committed.
func (d *DB) announce(added ...followUp) {
	for _, a := range added {
		d.announceRoute(a.route)
		d.noteOwed(a.owed)
	}
}

// stageFinish adds to b the end of the task t. Nothing else gives a task a
// finished status, whatever ended it: a result, a nack, a cancel, the reaper or
// the lease repair of a claim. So every finished task can be listed, and every
// failed one, and no other, is dead-lettered and can be requeued (ADR 0016). The
// caller removes the entry of a task that ends while it waits from the queue.
//
// A failed task can lead to a new one for the dead-letter topic of its queue, and
// any task to a callback. The caller passes them to announce once b is committed.
func (d *DB) stageFinish(b *pebbledb.Batch, t *domain.Task, end ending, now time.Time) (followUp, error) {
	eventID := d.eventOf(t)
	t.Status, t.LastKnownLocation, t.Error = end.status, domain.LocationNone, end.failure
	var added followUp
	var entries error
	if end.status == domain.StatusFailed {
		t.LastKnownLocation = domain.LocationDLQ
		if added.route, entries = d.stageRoute(b, t, now); entries != nil {
			return followUp{}, entries
		}
		entries = b.Set(KeyDLQ(t.Command, t.TenantID, t.ID), nil, nil)
	}
	if d.keepsFinished() {
		t.FinishedAt = &now
		entries = errors.Join(entries, b.Set(doneKey(t), []byte(end.status), nil))
		d.tasksFinished.Add(1)
	}
	var err error
	added.owed, err = d.stageCallback(b, eventID, t, end, now, now)
	return added, errors.Join(entries, err, d.stageAttemptEnd(b, t, end.attempt, now))
}

// stageReady adds to b the move of t, which is in progress, to the place seq
// among the ready tasks of its priority.
func (d *DB) stageReady(b *pebbledb.Batch, t *domain.Task, seq uint64, ended domain.Attempt, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationPending, ""
	return errors.Join(setReady(b, t, seq), d.stageAttemptEnd(b, t, ended, now))
}

// stageDelayed adds to b the move of t, which is in progress, to the delayed
// set until visibleAt.
func (d *DB) stageDelayed(b *pebbledb.Batch, t *domain.Task, visibleAt time.Time, back comeback, ended domain.Attempt, now time.Time) error {
	t.Status, t.LastKnownLocation, t.Error = domain.StatusPending, domain.LocationDelayed, ""
	return errors.Join(setDelayed(b, t, visibleAt, back.seq, back.inOrder), d.stageAttemptEnd(b, t, ended, now))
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
// that belongs to it. Of a callback that stayed nobody would ever get rid.
func (d *DB) stageRemoval(b *pebbledb.Batch, t *domain.Task) error {
	return errors.Join(stageRemovalAlone(b, t), d.stageForgetCallbacks(b, t))
}

// stageRemovalAlone is stageRemoval without the callbacks of t. It reads nothing.
// A result that stayed would be handed to a later task that takes the ID (ADR
// 0008). An index entry that stayed would point at nothing, and the dead-letter
// count would include it for good.
func stageRemovalAlone(b *pebbledb.Batch, t *domain.Task) error {
	return errors.Join(
		b.Delete(KeyTask(t.ID), nil),
		b.Delete(KeyResult(t.ID), nil),
		stageUnlist(b, t),
		dropDeadLetterEntry(b, t),
	)
}
