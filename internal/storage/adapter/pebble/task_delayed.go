package pebble

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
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
	if r.db.waiting.of(cmd, tenantID).Delayed <= 0 {
		return 0, nil
	}
	if r.crowded(refOf(cmd, tenantID)) {
		return 0, nil // the claims take what is in line first
	}
	// Single-flight concurrent sweeps for the same (cmd, tenant). Two
	// workers hitting this in parallel would otherwise read the same
	// delayed range, each write a new KeyPending for every id with a
	// fresh seq, and each publish a hint on the queue channel — so the
	// same task gets claimed twice. Only the second claim wins the
	// in-progress bit, but BOTH workers think they own it, and the
	// loser's Submit then fails with task_not_in_progress once the
	// first worker finalizes the task. Taking them or leaving (vs a
	// mutex) means concurrent Claim callers don't block waiting for
	// the sweep — they fall through to the channel pop and pick up
	// the hints the winning sweeper publishes.
	free, ok := r.takeDelayed(cmd, tenantID)
	if !ok {
		return 0, nil
	}
	defer free()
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
		due        time.Time
		note       entryNote
	}
	batchEntries := make([]entry, 0, limit)
	delayed := r.db.entriesOf(cmd, tenantID, domain.QueueStateDelayed)
	ordered := false // asked only for a task with a concurrency key
	for valid := it.First(); valid && len(batchEntries) < limit; valid = it.Next() {
		if e, ok := delayed.find(it.Key()); ok {
			due := entry{delayedKey: bytes.Clone(it.Key()), id: string(e.ID), due: secondsTime(e.Order), note: readNote(it.Value())}
			ordered = ordered || due.note.key != ""
			batchEntries = append(batchEntries, due)
		}
	}
	if len(batchEntries) == 0 {
		return 0, nil
	}

	if ordered {
		lim, err := r.db.limitsOf(ctx, cmd, tenantID)
		if err != nil {
			return 0, err
		}
		ordered = lim.keys.ordered
	}

	// The entries only say which tasks may be due. Under their stripes the
	// tasks are read, and nothing changes them until the move is committed.
	ids := make([]string, len(batchEntries))
	for i, e := range batchEntries {
		ids[i] = e.id
	}
	stripes := r.db.lockTasks(ids)
	defer stripes.Unlock()

	// A task may have been deleted since its entry was listed, and its ID used
	// again. The new task has an entry of its own, with its own time.
	listed := batchEntries
	batchEntries = batchEntries[:0]
	for _, e := range listed {
		waits, err := r.db.Has(e.delayedKey)
		if err != nil {
			return 0, err
		}
		if waits {
			batchEntries = append(batchEntries, e)
		}
	}

	b := r.db.Batch()
	defer b.Close()
	moved := 0
	// We need to publish each moved entry on the channel *after* commit
	// so consumers can't pick up an id whose pending key isn't durable yet.
	type moveOf struct {
		readyTask
		inOrder bool
	}
	published := make([]moveOf, 0, len(batchEntries))
	movedIDs := make(map[string]struct{}, len(batchEntries))
	// Expired rows retire together in one batch before the move commits.
	var expired []*domain.Task
	expiredIDs := map[string]struct{}{}
	for _, e := range batchEntries {
		taskJSON, err := r.db.Get(KeyTask(e.id))
		if errors.Is(err, ErrNotFound) {
			// Ghost delayed entry — drop and keep going.
			_ = b.Delete(e.delayedKey, nil)
			continue
		}
		if err != nil {
			return moved, err
		}
		var t domain.Task
		if err := sonic.Unmarshal(taskJSON, &t); err != nil || !inQueue(&t, cmd, tenantID) {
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
		// the delayed set. Before v0.6.0 the reaper and the claim path could
		// both requeue one expired lease, and each left a key with its own
		// jittered score. Once the first key moved the task, the second would
		// reset a re-claimed task to PENDING with no worker (its owner's
		// result is then refused as not_lease_owner) or resurrect a completed one.
		// Drop such a key only.
		if _, dup := movedIDs[e.id]; dup || !coretask.AwaitsDelayedMove(&t) {
			if err := b.Delete(e.delayedKey, nil); err != nil {
				return moved, err
			}
			continue
		}
		movedIDs[e.id] = struct{}{}
		inOrder, seq := ordered && e.note.seq != 0, e.note.seq
		if !inOrder {
			seq = r.db.NextSeq()
		}
		t.Status = domain.StatusPending
		t.LastKnownLocation = domain.LocationPending
		t.WorkerID = ""
		t.LeaseUntil = ""
		// It is ready since its time came, however late a claim looks.
		if e.due.After(t.UpdatedAt) {
			t.UpdatedAt = e.due.In(now.Location())
		}
		updated, _ := sonic.Marshal(&t)
		if err := b.Delete(e.delayedKey, nil); err != nil {
			return moved, err
		}
		if err := setReady(b, &t, seq); err != nil {
			return moved, err
		}
		if err := b.Set(KeyTask(e.id), updated, nil); err != nil {
			return moved, err
		}
		published = append(published, moveOf{readyTask{task: &t, seq: seq}, inOrder})
		moved++
	}
	retired, err := r.db.purgeAbsoluteRows(expired)
	if err != nil {
		return 0, err
	}
	// A row that did not retire keeps its delayed key for a later sweep.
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
	for _, p := range published {
		if p.inOrder {
			r.rejoin(p.task, p.seq)
		} else {
			r.publish(p.task, p.seq)
		}
	}
	// The tasks that held their keys are in line now, so nobody passes them.
	for _, e := range batchEntries {
		if _, keep := kept[e.id]; e.note.held && !keep {
			r.leases.endHold(e.id)
		}
	}
	if moved > 0 {
		r.db.NoteQueueActivity(cmd, tenantID)
	}
	return moved, nil
}

func (r *TaskRepository) requeueExpired(ctx context.Context, cmd domain.Command, inspectLimit, maxAttemptsDefault int, tenantID string) (int, error) {
	if inspectLimit <= 0 {
		inspectLimit = defaultInspectLimit
	}
	leased := r.db.entriesOf(cmd, tenantID, domain.QueueStateInProgress)
	it, err := r.db.Iter(leased.bounds())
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
		if e, ok := leased.find(it.Key()); ok {
			candidates = append(candidates, entry{id: string(e.ID), inprog: bytes.Clone(it.Key())})
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	now := r.now().Unix()
	limits := coretask.Limits{MaxAttempts: maxAttemptsDefault}
	moved := 0
	for _, c := range candidates {
		if e, ok := r.leases.Get(c.id); ok && e.untilU > now {
			continue // still leased
		}
		ended, err := r.repairLease(ctx, c.id, c.inprog, limits)
		if err != nil {
			return moved, err
		}
		if ended {
			moved++
		}
	}
	return moved, nil
}
