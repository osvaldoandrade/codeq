package pebble

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the outbox (ADR 0026): the callbacks that the server owes to
// the producers of tasks that have ended.
//
// A callback is two keys. outbox/body holds the event as every attempt sends it.
// The other key holds the callback.Delivery and says where it stands: outbox/due
// while it is pending, outbox/failed once it was given up. The batch that ends the
// task writes both (outbox_stage.go), and one that has arrived has neither.
//
// The pending callbacks lie in lanes, one for each tenant and destination, and in
// a lane by the time at which they are due. So nobody has to read past those of a
// receiver that is down to find those of another one.
//
// The body does not point at the task or at its result, because the callback has
// to outlive both. The task can be deleted, purged, requeued or cleaned up while
// the callback is pending, and one with an absolute deadline that was completed
// is gone at once (ADR 0012). A callback that was given up is different: it
// belongs to the task and goes with it.
//
// What is in a task with an absolute deadline is gone when that has passed
// (ADR 0010). The body of its callback therefore is the event without its content
// (callback.Event.WithoutContent), and the whole event is a third key,
// outbox/content, which begins with the deadline. Attempts send the whole event
// until then, and a sweep removes it.

// Outbox is the outbox of one shard.
type Outbox struct {
	db *DB
	// clock, when set, replaces time.Now. Tests use it.
	clock func() time.Time
}

// NewOutbox returns the outbox of db.
func NewOutbox(db *DB) *Outbox { return &Outbox{db: db} }

func (o *Outbox) now() time.Time {
	if o.clock != nil {
		return o.clock()
	}
	return time.Now()
}

// OnOwed makes the store call note for every callback that becomes due, once it is
// committed. note runs on the path of whoever ends a task, so it must not wait.
func (o *Outbox) OnOwed(note func(lane callback.Lane, dueAt time.Time)) { o.db.onOwed.Store(&note) }

// noteOwed tells whoever delivers the callbacks of this store of those that were
// just committed. A nil among them is a task without a callback.
func (d *DB) noteOwed(owed ...*callback.Delivery) {
	note := d.onOwed.Load()
	if note == nil {
		return
	}
	for _, delivery := range owed {
		if delivery != nil {
			(*note)(delivery.Lane(), delivery.DueAt)
		}
	}
}

// Leadership names the leadership in which this node delivers the callbacks of
// the shard. It fails when the node does not lead, and waits, as long as ctx
// allows, until a new leader has applied what the leaders before it committed.
func (o *Outbox) Leadership(ctx context.Context) (uint64, error) { return o.db.currentLeadership(ctx) }

// Leads reports whether the leadership still lasts, as far as this node knows. It
// costs a few atomic loads.
func (o *Outbox) Leads(leadership uint64) bool {
	src, replicated := o.db.repl.(leadershipSource)
	return o.db.RequireWriteLeader() == nil && (!replicated || src.LeadershipEpoch() == leadership)
}

// read runs fn on the store. Callbacks are delivered outside of any request, so
// nothing else keeps the store open meanwhile.
func (o *Outbox) read(fn func() error) error {
	err := ErrClosed
	o.db.runOpen(func() { err = fn() })
	return err
}

// Lanes returns up to limit lanes behind after that have a pending callback, each
// with the time at which the first one is due. more says that there are others. It
// jumps from lane to lane, however many callbacks they hold.
func (o *Outbox) Lanes(after callback.Lane, limit int) (lanes []callback.LaneDue, more bool, err error) {
	err = o.read(func() error {
		lower := []byte(pOutboxDue)
		it, err := o.db.Iter(lower, prefixUpper(lower))
		if err != nil {
			return err
		}
		defer it.Close()
		valid := it.First()
		if after != (callback.Lane{}) {
			valid = it.SeekGE(prefixUpper(prefixLane(after)))
		}
		for ; valid && len(lanes) < limit; valid = it.SeekGE(prefixUpper(prefixLane(lanes[len(lanes)-1].Lane))) {
			lanes = append(lanes, readOwedKey(it.Key()).LaneDue)
		}
		more = valid
		return it.Error()
	})
	return lanes, more, err
}

// Due returns up to limit callbacks of lane that are due at or after from and not
// after now, in that order and without those that skip knows. next is when the
// first one behind them is due, or the zero time when the lane has no other.
//
// The keys of callbacks that have arrived stay in Pebble as tombstones for a
// while, and they are at the head of the lane. from lets the caller begin behind
// them.
//
// One end of a task can be committed twice: a commit with an unknown outcome takes
// effect after all, and so does the one of the worker who has tried again. That
// makes two entries and, because the event is the same, one body. When one of them
// has arrived the other has lost its body, and Due drops it.
func (o *Outbox) Due(lane callback.Lane, from, now time.Time, limit int, skip func(eventID string) bool) (owed []callback.Owed, next time.Time, err error) {
	err = o.read(func() (err error) {
		owed, next, err = o.due(lane, from, now, limit, skip)
		return err
	})
	return owed, next, err
}

func (o *Outbox) due(lane callback.Lane, from, now time.Time, limit int, skip func(eventID string) bool) (owed []callback.Owed, next time.Time, err error) {
	it, err := o.db.Iter(keyLaneFrom(lane, from), prefixUpper(prefixLane(lane)))
	if err != nil {
		return nil, next, err
	}
	defer it.Close()
	stale := o.db.Batch()
	defer stale.Close()
	for valid := it.First(); valid; valid = it.Next() {
		key := readOwedKey(it.Key())
		if skip(key.eventID) {
			continue
		}
		if len(owed) == limit || key.DueAt.After(now) {
			next = key.DueAt
			break
		}
		if owed, err = o.load(owed, it, key.eventID, stale); err != nil {
			return nil, next, err
		}
	}
	if err := it.Error(); err != nil || stale.Empty() {
		return owed, next, err
	}
	return owed, next, o.db.commitBatchRaw(stale)
}

// load adds the callback at it to owed or, when its event has arrived, the removal
// of its entry to stale. An entry that cannot be decoded is reported and left
// where it is, or those behind it would wait for good.
func (o *Outbox) load(owed []callback.Owed, it *pebbledb.Iterator, eventID string, stale *pebbledb.Batch) ([]callback.Owed, error) {
	body, err := o.db.Get(keyOutboxBody(eventID))
	if errors.Is(err, ErrNotFound) {
		return owed, stale.Delete(it.Key(), nil)
	}
	if err != nil {
		return nil, fmt.Errorf("callback %s: %w", eventID, err)
	}
	loaded := callback.Owed{Body: body}
	if err := json.Unmarshal(it.Value(), &loaded.Delivery); err != nil {
		slog.Error("a callback cannot be read", "event", "codeq_callback_unreadable", "id", eventID, "err", err)
		return owed, nil
	}
	if err := o.addContent(&loaded, stale); err != nil {
		return nil, fmt.Errorf("content of callback %s: %w", eventID, err)
	}
	return append(owed, loaded), nil
}

// addContent puts the whole event of a task with an absolute deadline into owed, as
// long as that has not passed. If the topic has got a shorter retention since the
// task ended, the content goes here, before its sweep, which knows the old deadline.
func (o *Outbox) addContent(owed *callback.Owed, stale *pebbledb.Batch) error {
	if owed.ContentUntil.IsZero() {
		return nil
	}
	key := keyOutboxContent(owed.ContentUntil, owed.ID)
	whole, err := o.db.Get(key)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	policy, err := o.db.policyFor(context.Background(), owed.Command, owed.TenantID)
	if err != nil {
		return err
	}
	until := owed.ContentUntil
	if policy.AbsoluteExpiry {
		until = applyAbsolutePolicyDeadline(&domain.Task{CreatedAt: owed.TaskCreatedAt}, policy.Policy, until)
	}
	if !o.db.expiryTime().Before(until) {
		return stale.Delete(key, nil)
	}
	owed.Body = whole
	return nil
}

// Delivered removes the callback d, which has arrived. Like the other outcomes of
// an attempt it reports false, and changes nothing, when d is not as it was before
// the attempt: another leader has made one meanwhile, and its outcome counts.
func (o *Outbox) Delivered(ctx context.Context, d callback.Delivery) (bool, error) {
	return o.settle(ctx, &d, func(b *pebbledb.Batch) error { return stageForgetEvent(b, &d) })
}

// Postpone puts next, which is d after an attempt that failed, in the place of d.
func (o *Outbox) Postpone(ctx context.Context, d, next callback.Delivery) (bool, error) {
	return o.settle(ctx, &d, func(b *pebbledb.Batch) error { return stageOwed(b, &next) })
}

// stageOwed adds to b the entry of a pending callback.
func stageOwed(b *pebbledb.Batch, d *callback.Delivery) error {
	entry, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode callback: %w", err)
	}
	return b.Set(keyOutboxDue(d), entry, nil)
}

// GiveUp ends the attempts to deliver d. given is d after the last one. The
// callback stays with its task until that is removed. kept is false when the task
// is gone already: nothing would ever remove the callback then, so it goes too.
func (o *Outbox) GiveUp(ctx context.Context, d, given callback.Delivery) (settled, kept bool, err error) {
	release := func() {}
	defer func() { release() }()
	settled, err = o.settle(ctx, &d, func(b *pebbledb.Batch) error {
		var err error
		if kept, release, err = o.holdTask(&d); err != nil {
			return err
		}
		if !kept {
			return stageForgetEvent(b, &d)
		}
		entry, err := json.Marshal(given)
		if err != nil {
			return fmt.Errorf("encode callback: %w", err)
		}
		return b.Set(keyOutboxFailed(&given), entry, nil)
	})
	return settled, settled && kept, err
}

// holdTask reports whether the task of d is still stored, and keeps it stored
// until release is called. The caller holds the stripe of the task, which is
// enough for most. A task with an absolute deadline is removed under absoluteMu.
func (o *Outbox) holdTask(d *callback.Delivery) (held bool, release func(), err error) {
	release = func() {}
	task, err := o.db.absoluteTaskRow(d.TaskID)
	if task != nil && task.ExpiresAt != nil {
		o.db.absoluteMu.Lock()
		release = o.db.absoluteMu.Unlock
		task, err = o.db.absoluteTaskRow(d.TaskID)
	}
	return task != nil && task.TenantID == d.TenantID && task.CreatedAt.Equal(d.TaskCreatedAt), release, err
}

// settle removes the pending entry of d and commits that with what outcome adds,
// unless the entry is not the one that d was read from.
func (o *Outbox) settle(ctx context.Context, d *callback.Delivery, outcome func(*pebbledb.Batch) error) (settled bool, err error) {
	if err := o.db.RequireCurrentLeader(ctx); err != nil {
		return false, err
	}
	err = o.read(func() error {
		stripe := o.db.lockTask(d.TaskID)
		defer stripe.Unlock()
		stored, err := o.stored(keyOutboxDue(d))
		if err != nil || stored == nil || stored.Attempts != d.Attempts {
			return err
		}
		b := o.db.Batch()
		defer b.Close()
		err = errors.Join(b.Delete(keyOutboxDue(d), nil), outcome(b))
		if err == nil {
			err = o.db.commitBatchRaw(b)
		}
		settled = err == nil
		return err
	})
	return settled, err
}

// stored reads the callback at key, or nil when there is none.
func (o *Outbox) stored(key []byte) (*callback.Delivery, error) {
	entry, err := o.db.Get(key)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d callback.Delivery
	if err := json.Unmarshal(entry, &d); err != nil {
		return nil, fmt.Errorf("decode callback: %w", err)
	}
	return &d, nil
}

// Backlog counts the callbacks of the shard. It reads every key of the outbox but
// no entry.
func (o *Outbox) Backlog(ctx context.Context) (backlog callback.Backlog, err error) {
	err = o.read(func() error {
		err := o.eachKey(ctx, []byte(pOutboxDue), func(key []byte) {
			backlog.Pending++
			if at := occurredAt(key); backlog.Oldest.IsZero() || at.Before(backlog.Oldest) {
				backlog.Oldest = at
			}
		})
		return errors.Join(err, o.eachKey(ctx, []byte(pOutboxFailed), func([]byte) { backlog.Failed++ }))
	})
	return backlog, err
}

// keysPerCheck is how many keys a long scan reads before it looks whether anybody
// still wants its answer.
const keysPerCheck = 4096

func (o *Outbox) eachKey(ctx context.Context, prefix []byte, fn func(key []byte)) error {
	it, err := o.db.Iter(prefix, prefixUpper(prefix))
	if err != nil {
		return err
	}
	defer it.Close()
	read := 0
	for valid := it.First(); valid; valid = it.Next() {
		if read++; read%keysPerCheck == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		fn(it.Key())
	}
	return it.Error()
}

// List returns up to limit callbacks of a tenant that are in state: the pending
// ones by lane and in the order in which they are due, those that were given up by
// their task. cursor is the one of the page before. An entry that cannot be decoded
// is left out, like such a task in the listing of tasks.
func (o *Outbox) List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	prefix := prefixOutboxState(tenantID, state)
	_, after, err := resumePoint([]keyRange{{prefix, prefixUpper(prefix)}}, cursor)
	if err != nil {
		return nil, err
	}
	it, err := o.db.Iter(prefix, prefixUpper(prefix))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	valid := it.First()
	if after != nil {
		if valid = it.SeekGE(after); valid && bytes.Equal(it.Key(), after) {
			valid = it.Next()
		}
	}
	page := &callback.Page{Deliveries: []callback.Delivery{}}
	var last []byte
	for ; valid; valid = it.Next() {
		if len(page.Deliveries) == limit {
			page.NextCursor = base64.RawURLEncoding.EncodeToString(last)
			break
		}
		var d callback.Delivery
		if json.Unmarshal(it.Value(), &d) != nil {
			continue
		}
		page.Deliveries = append(page.Deliveries, d)
		last = append(last[:0], it.Key()...)
	}
	return page, errors.Join(it.Error(), ctx.Err())
}

// ErrNoCallback answers a question about a callback that the tenant does not have:
// it has arrived, its task is gone, or there never was one.
var ErrNoCallback = domain.ErrNotFound.Withf("no such callback")

// Redeliver starts a new round of attempts for a callback of a tenant that was
// given up, in one commit with the audit record of the administrator who asks for
// it. One that is pending is left as it is.
func (o *Outbox) Redeliver(ctx context.Context, tenantID, eventID string) error {
	taskID, ok := callback.TaskOf(eventID)
	if !ok {
		return ErrNoCallback
	}
	if err := o.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	stripe := o.db.lockTask(taskID)
	defer stripe.Unlock()
	failed := append(prefixOutboxFailed(tenantID, taskID), eventID...)
	d, err := o.stored(failed)
	if err != nil {
		return err
	}
	if d == nil {
		audit.FromContext(ctx).Unchanged()
		return o.requirePending(tenantID, eventID)
	}
	audit.FromContext(ctx).Text(audit.DetailTaskID, taskID)
	held, release, err := o.holdTask(d)
	defer release()
	if err != nil {
		return err
	}
	if !held {
		return ErrNoCallback
	}
	again := d.Again(o.now())
	b := o.db.Batch()
	defer b.Close()
	if err := errors.Join(b.Delete(failed, nil), stageOwed(b, &again)); err != nil {
		return err
	}
	if err := commitAuditedWith(ctx, b, o.db.commitBatchRaw); err != nil {
		return err
	}
	o.db.stored(ctx)
	o.db.noteOwed(&again)
	return nil
}

// requirePending returns ErrNoCallback unless the tenant has a callback with this
// ID. The time at which it is due, which its key begins with, is not known, but
// its body names the tenant.
func (o *Outbox) requirePending(tenantID, eventID string) error {
	body, err := o.db.Get(keyOutboxBody(eventID))
	if errors.Is(err, ErrNotFound) {
		return ErrNoCallback
	}
	if err != nil {
		return err
	}
	var event struct {
		TenantID string `json:"tenantId"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return fmt.Errorf("decode event: %w", err)
	}
	if event.TenantID != tenantID {
		return ErrNoCallback
	}
	return nil
}
