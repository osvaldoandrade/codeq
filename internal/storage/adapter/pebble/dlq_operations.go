package pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// dlqRequeueChunk bounds the tasks one bulk-requeue commit moves. It
	// keeps each replicated log entry small and holds each task only for
	// one commit, so claims never wait behind a long bulk call.
	dlqRequeueChunk = 64
	// reservePoll is how often an admin operation re-checks a task (or a
	// delayed bucket) that a claim or another operation holds. Holders keep
	// it for one read and one commit.
	reservePoll = time.Millisecond
	// scoreLen is the width of the sequence or score segment that pending
	// and delayed index keys carry before "/<id>".
	scoreLen = 8
)

// readyEntry locates the pending index entry of a task, as the claim hint
// that points at it does.
type readyEntry struct {
	cmd      domain.Command
	tenantID string
	prio     int
	seq      uint64
}

// readyTask is a task with the sequence of its ready entry.
type readyTask struct {
	task *domain.Task
	seq  uint64
}

// ---------- reservation ----------

// waitUntil polls try until it succeeds or ctx ends.
func (r *TaskRepository) waitUntil(ctx context.Context, try func() bool) error {
	for !try() {
		r.db.stripes.noteWait()
		timer := time.NewTimer(reservePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// tryReserve marks taskID in flight unless a claim or another admin
// operation already moves it. It is the in-flight set claims use: popHint
// skips an in-flight task, and a claim keeps its own mark until its commit. So
// a reserved task cannot be claimed, and a task that is being claimed cannot
// be reserved. A hint that is published or met meanwhile is sent on release.
//
// The mark keeps claims away. The stripe of the task, which every admin
// operation takes after it, keeps away everything else: a nack, a defer, a
// result, the end of a lease.
func (r *TaskRepository) tryReserve(taskID string) bool {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if _, busy := r.inflight[taskID]; busy {
		return false
	}
	r.inflight[taskID] = flight{}
	r.noteFootprintLocked()
	return true
}

func (r *TaskRepository) reserve(ctx context.Context, taskID string) error {
	return r.waitUntil(ctx, func() bool { return r.tryReserve(taskID) })
}

func (r *TaskRepository) release(taskID string) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	r.landLocked(taskID)
	r.noteFootprintLocked()
}

// releaseAll gives back what reserveFree has returned.
func (r *TaskRepository) releaseAll(held map[string]struct{}) {
	for id := range held {
		r.release(id)
	}
}

// lockDelayed takes the delayed tasks of (cmd, tenant), waiting while the
// delayed sweep has them, so the sweep cannot move a task out of that bucket
// until the returned unlock runs.
func (r *TaskRepository) lockDelayed(ctx context.Context, cmd domain.Command, tenantID string) (unlock func(), err error) {
	err = r.waitUntil(ctx, func() (ok bool) {
		unlock, ok = r.takeDelayed(cmd, tenantID)
		return ok
	})
	return unlock, err
}

// ---------- requeue one task ----------

// RequeueDLQTask moves a dead-lettered task back to the tail of the ready
// bucket of its priority. The task restarts as a new run: PENDING, no
// attempts, no deferrals, no error, no worker and no stored result, so it has
// all its deliveries and all its deferrals again. Its attempt log stays. Its
// entries among the dead letters and the finished tasks are removed in the same
// replicated batch. The task is reserved like a claim for the whole
// read-check-write.
func (r *TaskRepository) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	task, seq, err := r.requeueReserved(ctx, taskID)
	if err != nil {
		return nil, err
	}
	r.db.stored(ctx)
	r.publish(task, seq)
	return task, nil
}

func (r *TaskRepository) requeueReserved(ctx context.Context, taskID string) (*domain.Task, uint64, error) {
	if err := r.reserve(ctx, taskID); err != nil {
		return nil, 0, err
	}
	defer r.release(taskID)
	stripe := r.db.lockTask(taskID)
	defer stripe.Unlock()
	task, err := r.Get(ctx, taskID)
	if err != nil {
		return nil, 0, err
	}
	audit.FromContext(ctx).Text(audit.DetailCommand, string(task.Command))
	dlqKey := KeyDLQ(task.Command, task.TenantID, taskID)
	inDLQ, err := r.db.Has(dlqKey)
	if err != nil {
		return nil, 0, err
	}
	if task.Status != domain.StatusFailed || !inDLQ {
		return nil, 0, domain.ErrTaskNotInDLQ
	}
	b := r.db.Batch()
	defer b.Close()
	seq, err := r.stageRequeue(b, task, dlqKey)
	if err != nil {
		return nil, 0, err
	}
	if err := r.db.commitAudited(ctx, b); err != nil {
		return nil, 0, fmt.Errorf("commit requeue: %w", err)
	}
	return task, seq, nil
}

// stageRequeue rewrites task as a fresh PENDING run and adds to b the writes
// that move it from dlqKey to the tail of its ready bucket. It returns the
// pending sequence of the new entry.
//
// The new entry is behind all others also in an ordered queue: the later tasks of
// the concurrency key have gone on without the dead letter.
//
// The deduplication key (ADR 0004) is not re-acquired: a requeue retries the
// task, like a nack retry, and is not a new create. The key was released when
// the task was first claimed and may now be held by a newer waiting task of
// the same key; DeduplicationKey stays on the body as a record, and
// releaseDedupe leaves the mapping alone unless it names this task.
func (r *TaskRepository) stageRequeue(b *pebbledb.Batch, task *domain.Task, dlqKey []byte) (uint64, error) {
	unlisted := stageUnlist(b, task)
	task.FinishedAt = nil
	task.Status = domain.StatusPending
	task.LastKnownLocation = domain.LocationPending
	task.Attempts = 0
	task.Deferrals = 0
	task.Error = ""
	task.WorkerID = ""
	task.LeaseUntil = ""
	task.ResultKey = ""
	task.Progress = nil
	coretask.ForgetCancel(task)
	task.UpdatedAt = r.now()
	body, err := sonic.Marshal(task)
	if err != nil {
		return 0, fmt.Errorf("marshal task: %w", err)
	}
	seq := r.db.NextSeq()
	return seq, errors.Join(
		unlisted,
		b.Delete(dlqKey, nil),
		b.Delete(KeyResult(task.ID), nil),
		setReady(b, task, seq),
		b.Set(KeyTask(task.ID), body, nil),
	)
}

// ---------- requeue a dead-letter queue ----------

// RequeueDLQ requeues up to limit tasks of the (cmd, tenant) dead-letter
// queue, in task ID order, committing at most dlqRequeueChunk of them per
// batch. An entry whose task is gone, is no longer FAILED or belongs to
// another queue is stale and is dropped in the same batch; an entry whose
// task another operation holds is skipped. Remaining reports whether the
// dead-letter queue still holds entries after the call. A failure keeps the
// chunks already committed.
func (r *TaskRepository) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	out := &domain.DLQRequeue{}
	var after []byte
	for out.Requeued < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		moved, last, err := r.requeueDLQChunk(cmd, tenantID, after, min(limit-out.Requeued, dlqRequeueChunk))
		if err != nil {
			return nil, err
		}
		audit.FromContext(ctx).Count(audit.DetailRequeued, moved)
		out.Requeued += moved
		if last == nil {
			break
		}
		after = last
	}
	remaining, err := r.db.entriesOf(cmd, tenantID, domain.QueueStateDLQ).exist()
	if err != nil {
		return nil, err
	}
	out.Remaining = remaining
	return out, nil
}

// requeueDLQChunk handles up to want dead-letter entries after the key
// after (from the start when nil) in one batch. It returns how many tasks
// it requeued and the last entry it visited, or nil when none is left.
func (r *TaskRepository) requeueDLQChunk(cmd domain.Command, tenantID string, after []byte, want int) (int, []byte, error) {
	keys, err := r.dlqKeysAfter(cmd, tenantID, after, want)
	if err != nil || len(keys) == 0 {
		return 0, nil, err
	}
	staged, err := r.requeueEntries(cmd, tenantID, keys)
	if err != nil {
		return 0, nil, err
	}
	for _, s := range staged {
		r.publish(s.task, s.seq)
	}
	return len(staged), keys[len(keys)-1], nil
}

// requeueEntries moves the dead letters of keys back in one commit, all but those that
// somebody else has in hand. It returns them for the caller to publish.
func (r *TaskRepository) requeueEntries(cmd domain.Command, tenantID string, keys [][]byte) ([]readyTask, error) {
	held := r.reserveFree(keys)
	defer r.releaseAll(held)
	stripes := r.db.lockTasks(slices.Collect(maps.Keys(held)))
	defer stripes.Unlock()
	b := r.db.Batch()
	defer b.Close()
	staged, err := r.stageDLQEntries(b, cmd, tenantID, keys, held)
	if err != nil {
		return nil, err
	}
	return staged, r.db.CommitBatch(b)
}

// dlqKeysAfter returns up to want dead-letter keys of (cmd, tenant) that
// sort after the key after.
func (r *TaskRepository) dlqKeysAfter(cmd domain.Command, tenantID string, after []byte, want int) ([][]byte, error) {
	dead := r.db.entriesOf(cmd, tenantID, domain.QueueStateDLQ)
	lower, upper := dead.bounds()
	return dead.keysAfter(keyRange{lower, upper}, after, want)
}

// reserveFree reserves the task of every key that no claim or other
// operation holds, and returns the reserved IDs.
func (r *TaskRepository) reserveFree(keys [][]byte) map[string]struct{} {
	held := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if id := indexedID(key); r.tryReserve(id) {
			held[id] = struct{}{}
		}
	}
	return held
}

// stageDLQEntries adds to b the requeue of every held entry and the removal
// of every held entry that is stale.
func (r *TaskRepository) stageDLQEntries(b *pebbledb.Batch, cmd domain.Command, tenantID string, keys [][]byte, held map[string]struct{}) ([]readyTask, error) {
	staged := make([]readyTask, 0, len(held))
	for _, key := range keys {
		id := indexedID(key)
		if _, ok := held[id]; !ok {
			continue
		}
		task, err := r.dlqTask(id, cmd, tenantID)
		if err != nil {
			return nil, err
		}
		if task == nil {
			if err := b.Delete(key, nil); err != nil {
				return nil, err
			}
			continue
		}
		seq, err := r.stageRequeue(b, task, key)
		if err != nil {
			return nil, err
		}
		staged = append(staged, readyTask{task: task, seq: seq})
	}
	return staged, nil
}

// dlqTask loads the task a dead-letter entry of (cmd, tenant) points at, or nil
// when the entry is a leftover (queuedTask). The retention sweep of releases
// before v0.6.0 deleted a FAILED body but not its entry.
func (r *TaskRepository) dlqTask(id string, cmd domain.Command, tenantID string) (*domain.Task, error) {
	return r.queuedTask(id, cmd, tenantID, func(t *domain.Task) bool { return t.Status == domain.StatusFailed })
}

// indexedID returns the task ID of a queue index key (its last segment).
func indexedID(key []byte) string {
	return string(key[bytes.LastIndexByte(key, '/')+1:])
}

// ---------- delete ----------

// DeleteTask removes a task that no worker holds: its body, its stored
// result and its queue index entry (ready, delayed or dead-letter), in one
// replicated batch. The task is reserved like a claim for the whole
// read-check-write, and a delayed task also holds the delayed-move flag of
// its bucket, so neither a claim nor the delayed sweep can bring it back.
// A deduplication mapping the task holds goes in the same batch. The TTL and
// idempotency entries stay until a sweep finds them; ADR 0009 explains why.
func (r *TaskRepository) DeleteTask(ctx context.Context, taskID string) error {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	if err := r.reserve(ctx, taskID); err != nil {
		return err
	}
	defer r.release(taskID)
	if err := r.deleteReserved(ctx, taskID); err != nil {
		return err
	}
	r.db.stored(ctx)
	return nil
}

// deleteReserved deletes a reserved task.
func (r *TaskRepository) deleteReserved(ctx context.Context, taskID string) error {
	task, err := r.Get(ctx, taskID)
	if err != nil {
		return err
	}
	audit.FromContext(ctx).Text(audit.DetailCommand, string(task.Command))
	if task.Status == domain.StatusInProgress {
		return domain.ErrTaskInProgress
	}
	if coretask.AwaitsDelayedMove(task) {
		// The sweep must not be on its way with the entry of this task.
		unlockDelayed, err := r.lockDelayed(ctx, task.Command, task.TenantID)
		if err != nil {
			return err
		}
		defer unlockDelayed()
	}
	stripe := r.db.lockTask(taskID)
	defer stripe.Unlock()
	// The sweep may have made the task ready since the first read, and
	// retention may have removed it. Nothing makes a reserved task start to
	// wait.
	if task, err = r.Get(ctx, taskID); err != nil {
		return err
	}
	entry, err := r.waitingEntry(task)
	if err != nil {
		return err
	}
	audit.FromContext(ctx).Text(audit.DetailStatus, string(task.Status))
	b := r.db.Batch()
	defer b.Close()
	err = errors.Join(r.stageDelete(b, task), stageDequeue(b, entry))
	if err == nil {
		err = r.db.commitAudited(ctx, b)
	}
	if err == nil && entry != nil {
		r.noteLeft(task)
	}
	return err
}

// stageDelete adds to b the removal of a task that no worker holds: its body,
// its stored result, and the entries whose key its body names. The entry of a
// ready or a delayed task is not one of them, and the caller adds it.
func (r *TaskRepository) stageDelete(b *pebbledb.Batch, task *domain.Task) error {
	return errors.Join(
		b.Delete(KeyTask(task.ID), nil),
		b.Delete(KeyResult(task.ID), nil),
		b.Delete(KeyDLQ(task.Command, task.TenantID, task.ID), nil),
		b.Delete(KeyInprog(task.Command, task.TenantID, task.ID), nil),
		stageUnlist(b, task),
		r.db.stageForgetCallbacks(b, task),
		// A waiting task that holds its deduplication key (ADR 0004)
		// releases it here. A create would already treat the key as free
		// once the body is gone, but nothing else ever removes the mapping.
		r.releaseDedupe(b, task),
	)
}

// ---------- leaving a queue without a claim ----------

// waitingEntry returns the key of the queue entry of t, pending or delayed. It
// is nil for a task that does not wait, and for one that has no entry. The
// sequence or the score in the key is not in the body, so this scans the task's
// own bucket.
func (r *TaskRepository) waitingEntry(t *domain.Task) ([]byte, error) {
	if t.Status != domain.StatusPending {
		return nil, nil
	}
	lower, upper := PrefixPendingPrio(t.Command, t.TenantID, coretask.NormalizePriority(t.Priority))
	if t.LastKnownLocation == domain.LocationDelayed {
		lower, upper = PrefixDelayed(t.Command, t.TenantID)
	}
	return r.findIndexEntry(lower, upper, t.ID)
}

// stageDequeue adds to b the removal of entry, as waitingEntry returned it.
func stageDequeue(b *pebbledb.Batch, entry []byte) error {
	if entry == nil {
		return nil
	}
	return b.Delete(entry, nil)
}

// noteLeft takes a task that has left its queue without a claim out of its
// concurrency key. t shows where it waited.
func (r *TaskRepository) noteLeft(t *domain.Task) {
	if t.LastKnownLocation == domain.LocationDelayed {
		r.leases.endHold(t.ID)
		return
	}
	if t.ConcurrencyKey != "" {
		r.forgetParked(t)
	}
}

// findIndexEntry returns the key of id in [lower, upper), whose keys are
// lower + <8-byte sequence or score> + "/" + <id>, or nil when there is
// none. The score is not recorded in the task body, so this scans the
// task's own bucket.
func (r *TaskRepository) findIndexEntry(lower, upper []byte, id string) ([]byte, error) {
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	idStart := len(lower) + scoreLen + 1
	for valid := it.First(); valid; valid = it.Next() {
		k := it.Key()
		if len(k) == idStart+len(id) && k[idStart-1] == '/' && string(k[idStart:]) == id {
			return bytes.Clone(k), nil
		}
	}
	return nil, it.Error()
}
