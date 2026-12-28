package pebble

import (
	"context"
	"errors"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// cleanupChunk bounds the tasks one cleanup commit removes, so a replicated
// log entry stays small whatever limit the caller asked for.
const cleanupChunk = 256

// dueEntry is one retention index entry and the finished task it pointed at
// when the index was scanned.
type dueEntry struct {
	key []byte
	id  string
}

// CleanupFinished removes up to limit finished tasks of one tenant whose
// retention had ended at `before`, with everything that belongs to them. It is
// the cleanup a tenant may ask for. Where topic policies are enforced the
// queue of a task says when that is (cleanupIndexed). A task that finished
// before they were goes by its entry in the time index.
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
		dropped, err := r.dropFinished(tenantID, chunk)
		if err != nil {
			return removed, err
		}
		audit.FromContext(ctx).Count(audit.DetailDeleted, dropped)
		removed += dropped
		lower = next
	}
	if removed >= limit || !r.db.indexesRetention() {
		return removed, nil
	}
	indexed, err := r.cleanupIndexed(ctx, tenantID, limit-removed, before)
	return removed + indexed, err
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
		chunk = append(chunk, dueEntry{key: append([]byte(nil), it.Key()...), id: id})
	}
	return chunk, nil, it.Error()
}

// finishedTaskOf returns the task id when it is a finished task of tenantID
// that retention may remove, and nil otherwise. A missing or undecodable body
// is not one: nothing says whose it was.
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
	if !task.Status.Finished() || task.FinishedAt != nil && r.db.indexesRetention() {
		return nil, nil
	}
	return task, nil
}

// dropFinished removes the tasks of chunk that are still finished in one commit
// and returns how many there were.
func (r *TaskRepository) dropFinished(tenantID string, chunk []dueEntry) (int, error) {
	if len(chunk) == 0 {
		return 0, nil
	}
	ids := make([]string, len(chunk))
	for i, e := range chunk {
		ids[i] = e.id
	}
	stripes := r.db.lockTasks(ids)
	defer stripes.Unlock()
	b := r.db.Batch()
	defer b.Close()
	dropped := make([]string, 0, len(chunk))
	for _, e := range chunk {
		staged, err := r.stageFinishedRemoval(b, tenantID, e)
		if err != nil {
			return 0, err
		}
		if staged {
			dropped = append(dropped, e.id)
		}
	}
	if len(dropped) == 0 {
		return 0, nil
	}
	if err := r.db.CommitBatch(b); err != nil {
		return 0, err
	}
	for _, id := range dropped {
		r.db.Leases.Delete(id)
	}
	return len(dropped), nil
}

// stageFinishedRemoval adds to b the removal of the task behind e, with
// everything that belongs to it, and of the retention entry itself. It reports
// false for a task that was requeued since the scan, which stays.
func (r *TaskRepository) stageFinishedRemoval(b *pebbledb.Batch, tenantID string, e dueEntry) (bool, error) {
	task, err := r.finishedTaskOf(e.id, tenantID)
	if err != nil || task == nil {
		return false, err
	}
	return true, errors.Join(b.Delete(e.key, nil), r.db.stageRemoval(b, task))
}
