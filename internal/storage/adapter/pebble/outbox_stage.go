package pebble

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds what the outbox gets from the batches of others: the callback
// of a task from the batch that ends it, and the removal of the callbacks that
// were given up from the batch that removes the task.

// SetCallbackOutbox sets how the store asks whether the cluster keeps the
// callbacks it owes in the outbox, which releases before v0.9.0 do not know. Nil
// means that it does not: a task then ends without an entry, and whoever ended it
// has to send the callback. The question is asked for every task with a webhook
// that ends; the answer may turn to true at any time, and never back. Call it
// before repositories start.
func (d *DB) SetCallbackOutbox(kept func() bool) { d.callbackOutbox = kept }

// eventOf returns the ID of the event with which t is about to end, or "" for a
// task whose end nobody asked to hear of. Call it before anything about t changes.
func (d *DB) eventOf(t *domain.Task) string {
	if t.Webhook == "" || d.callbackOutbox == nil || !d.callbackOutbox() {
		return ""
	}
	return callback.EventID(t)
}

// stageCallback adds to b the callback that tells the webhook of t how the task
// has ended, and returns it. eventID is what eventOf said before; without one
// there is no callback. The caller passes the callback to noteOwed once b is
// committed.
func (d *DB) stageCallback(b *pebbledb.Batch, eventID string, t *domain.Task, end ending, occurredAt, now time.Time) (*callback.Delivery, error) {
	if eventID == "" {
		return nil, nil
	}
	var result *domain.ResultRecord
	if end.submission.Result.Status != "" {
		result = &end.submission.Result
	}
	event := callback.NewEvent(eventID, t, end.reason, result, occurredAt)
	owed := callback.NewDelivery(event, t, now)
	owed.SentIn(end.submission.TraceParent, end.submission.TraceState)
	if err := d.stageEvent(b, &owed, t, event); err != nil {
		return nil, err
	}
	return &owed, stageOwed(b, &owed)
}

// stageEvent adds to b the event that owed is to deliver, which tells of t. If t has
// an absolute deadline, that is the event without its content, and the whole event
// apart from it, unless the deadline has passed.
func (d *DB) stageEvent(b *pebbledb.Batch, owed *callback.Delivery, t *domain.Task, event callback.Event) error {
	if t.ExpiresAt != nil {
		until, err := d.taskDeadline(t)
		if err != nil && !errors.Is(err, domain.ErrTaskExpired) {
			return err
		}
		if err == nil && d.expiryTime().Before(until) {
			owed.ContentUntil = until.UTC()
			if err := stageBody(b, keyOutboxContent(until, event.ID), event); err != nil {
				return err
			}
		}
		event = event.WithoutContent()
	}
	return stageBody(b, keyOutboxBody(event.ID), event)
}

func stageBody(b *pebbledb.Batch, key []byte, event callback.Event) error {
	body, err := event.Body()
	if err != nil {
		return err
	}
	return b.Set(key, body, nil)
}

// stageForgetEvent adds to b the removal of the event of c.
func stageForgetEvent(b *pebbledb.Batch, c *callback.Delivery) error {
	err := b.Delete(keyOutboxBody(c.ID), nil)
	if !c.ContentUntil.IsZero() {
		err = errors.Join(err, b.Delete(keyOutboxContent(c.ContentUntil, c.ID), nil))
	}
	return err
}

// stageRetiredCallback adds to b the callback of a task with an absolute deadline
// that ends with the result s and then leaves nothing else behind (ADR 0012).
func (d *DB) stageRetiredCallback(b *pebbledb.Batch, t *domain.Task, s coretask.Submission) (*callback.Delivery, error) {
	eventID := d.eventOf(t)
	if eventID == "" {
		return nil, nil
	}
	end, now := endingBy(t, s, ""), d.expiryTime()
	gone := *t
	gone.Status, gone.Error = end.status, end.failure
	return d.stageCallback(b, eventID, &gone, end, now, now)
}

// stageExpiry adds to b the callback of a task whose absolute deadline has
// passed. row is the task as it is stored, which the caller is about to remove
// under absoluteMu; without a row, somebody else has removed it and told of it. A
// task that ended before its deadline has had its event.
func (d *DB) stageExpiry(b *pebbledb.Batch, row *domain.Task, now time.Time) (*callback.Delivery, error) {
	if row == nil || row.Status.Finished() {
		return nil, nil
	}
	gone := *row
	gone.Status, gone.Error = callback.StatusExpired, ""
	occurredAt := now
	if row.ExpiresAt != nil && row.ExpiresAt.Before(now) {
		occurredAt = *row.ExpiresAt
	}
	return d.stageCallback(b, d.eventOf(row), &gone, ending{status: gone.Status}, occurredAt, now)
}

// stageForgetCallbacks adds to b the removal of the callbacks of t that were
// given up, because t goes. Those that are pending stay: whoever created the task
// wants to hear of its end, whatever becomes of the task afterwards.
func (d *DB) stageForgetCallbacks(b *pebbledb.Batch, t *domain.Task) error {
	if t.Webhook == "" {
		return nil
	}
	return d.stageForgetFailed(b, prefixOutboxFailed(t.TenantID, t.ID))
}

// stageForgetFailed is stageForgetCallbacks for many tasks, which it gets as their
// prefixes (prefixOutboxFailed).
func (d *DB) stageForgetFailed(b *pebbledb.Batch, prefixes ...[]byte) error {
	if len(prefixes) == 0 {
		return nil
	}
	it, err := d.Iter(prefixes[0], prefixUpper(prefixes[0]))
	if err != nil {
		return err
	}
	defer it.Close()
	for _, prefix := range prefixes {
		it.SetBounds(prefix, prefixUpper(prefix))
		for valid := it.First(); valid; valid = it.Next() {
			var given callback.Delivery
			_ = json.Unmarshal(it.Value(), &given) // the content of one that cannot be read goes at its deadline
			given.ID = string(it.Key()[len(prefix):])
			if err := errors.Join(b.Delete(it.Key(), nil), stageForgetEvent(b, &given)); err != nil {
				return err
			}
		}
		if err := it.Error(); err != nil {
			return err
		}
	}
	return nil
}

// sweepContent removes the content of the callbacks whose tasks are past their
// absolute deadline. Whoever delivers such a callback does not read it any more
// (Outbox.load). It needs no lock: once the deadline has passed nobody writes such
// a key, and one from a commit that was on its way is there for the next sweep.
func (d *DB) sweepContent() error {
	lower, upper := contentBefore(d.expiryTime())
	it, err := d.Iter(lower, upper)
	if err != nil {
		return err
	}
	var first []byte
	if it.First() {
		first = slices.Clone(it.Key())
	}
	if err := errors.Join(it.Error(), it.Close()); err != nil || first == nil {
		return err
	}
	b := d.Batch()
	defer b.Close()
	// Not from lower on: the store has to work more with every range that overlaps
	// the ones of the sweeps before.
	if err := b.DeleteRange(first, upper, nil); err != nil {
		return err
	}
	return d.commitBatchRaw(b)
}
