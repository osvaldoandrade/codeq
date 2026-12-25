package pebble

import (
	"context"
	"errors"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// cleanupChunk bounds the tasks one cleanup commit removes, so a replicated
// log entry stays small whatever limit the caller asked for.
const cleanupChunk = 256

// dueEntry is one retention index entry and the finished task it points at.
type dueEntry struct {
	key  []byte
	task *domain.Task
}

// CleanupFinished removes up to limit finished (completed or failed) tasks of
// one tenant whose retention entry is due at or before `before`: the body,
// its result, its dead-letter entry and that retention entry. It is the
// cleanup a tenant may ask for.
//
// Everything else stays: a task of another tenant and its retention entry, a
// task that is still pending or in progress, an entry whose body is already
// gone, and every task with an absolute deadline, which retires only through
// its own accounting. Those belong to the background reaper, whose sweep
// across tenants (CleanupExpired, Reaper.ttlSweep) this method never runs.
func (r *TaskRepository) CleanupFinished(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}
	lower, upper := dueRetentionRange(before)
	seen := make(map[string]struct{})
	removed := 0
	for removed < limit && lower != nil {
		chunk, next, err := r.finishedDue(ctx, tenantID, lower, upper, min(limit-removed, cleanupChunk), seen)
		if err != nil {
			return removed, err
		}
		if err := r.dropFinished(chunk); err != nil {
			return removed, err
		}
		removed += len(chunk)
		lower = next
	}
	return removed, nil
}

// dueRetentionRange is the span of the retention index due at or before t.
func dueRetentionRange(t time.Time) (lower, upper []byte) {
	lower, _ = PrefixTTL()
	upper = make([]byte, 0, len(pTTL)+8)
	upper = append(upper, pTTL...)
	upper = append(upper, be8(unixSeconds(t)+1)...)
	return lower, upper
}

// retentionEntryID returns the task ID of a retention index key, which is
// the prefix, eight bytes of due time, a slash and the ID.
func retentionEntryID(key []byte) (string, bool) {
	idAt := len(pTTL) + 8 + 1
	if len(key) <= idAt {
		return "", false
	}
	return string(key[idAt:]), true
}

// finishedDue scans [lower, upper) and returns the entries of up to limit
// finished tasks of tenantID, with the key to resume from, or nil once the
// span is exhausted. seen holds the tasks this cleanup already took: a task
// indexed under two due times is taken through the first entry only, and the
// second one is left for the reaper like every entry without a body.
func (r *TaskRepository) finishedDue(ctx context.Context, tenantID string, lower, upper []byte, limit int, seen map[string]struct{}) ([]dueEntry, []byte, error) {
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return nil, nil, err
	}
	defer it.Close()

	var chunk []dueEntry
	for valid := it.First(); valid; valid = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(chunk) == limit {
			return chunk, append([]byte(nil), it.Key()...), nil
		}
		id, ok := retentionEntryID(it.Key())
		if _, again := seen[id]; !ok || again {
			continue
		}
		task, err := r.finishedTaskOf(id, tenantID)
		if err != nil {
			return nil, nil, err
		}
		if task == nil {
			continue
		}
		seen[id] = struct{}{}
		chunk = append(chunk, dueEntry{key: append([]byte(nil), it.Key()...), task: task})
	}
	return chunk, nil, it.Error()
}

// finishedTaskOf returns the task id when it is a finished task of tenantID
// that retention may remove, without the payload, and nil otherwise. A missing
// or undecodable body is not one: nothing says whose it was.
func (r *TaskRepository) finishedTaskOf(id, tenantID string) (*domain.Task, error) {
	body, err := r.db.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task, decoded := decodeTask(body)
	if !decoded || task.TenantID != tenantID || task.ExpiresAt != nil {
		return nil, nil
	}
	if task.Status != domain.StatusCompleted && task.Status != domain.StatusFailed {
		return nil, nil
	}
	task.Payload, task.Progress = "", nil // a chunk holds up to cleanupChunk of them
	return task, nil
}

// dropFinished removes the body, the result, the dead-letter entry and the
// retention entry of every task of chunk in one commit.
func (r *TaskRepository) dropFinished(chunk []dueEntry) error {
	if len(chunk) == 0 {
		return nil
	}
	b := r.db.Batch()
	defer b.Close()
	for _, e := range chunk {
		// The result belongs to the removed body; a later task that reuses
		// the ID must not inherit it.
		for _, key := range [][]byte{e.key, KeyTask(e.task.ID), KeyResult(e.task.ID)} {
			if err := b.Delete(key, nil); err != nil {
				return err
			}
		}
		if err := dropDeadLetterEntry(b, e.task); err != nil {
			return err
		}
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	for _, e := range chunk {
		r.db.Leases.Delete(e.task.ID)
	}
	return nil
}
