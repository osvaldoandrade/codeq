package pebble

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the retention of finished tasks where topic policies are
// enforced (ADR 0020). A task is kept as long as its queue says, counted from
// the moment it finished, and a failed one as long as the queue keeps its dead
// letters. The finished index has the tasks of a queue in the order in which
// they finished, so the ones whose time is over are at its beginning.
//
// Two kinds of task go by the rules they always had. One that finished before
// the cluster kept the index has no entry in it and goes by the time index
// (dropExpiredBodies). One with an absolute deadline goes at its deadline
// (ADR 0010) and never earlier, whatever the retention of its queue.

const (
	// retentionChunk bounds the tasks one commit of retention removes, and so
	// the size of a replicated log entry.
	retentionChunk = 256
	// retentionScan bounds the index entries one chunk looks at. The entries
	// of failed tasks lie between the ones of completed tasks, which mostly go
	// at another time.
	retentionScan = 10_000
)

// indexesRetention reports whether finished tasks go by the finished index.
func (d *DB) indexesRetention() bool { return d.enforcesPolicies() && d.keepsFinished() }

// stageTimeEntry adds to b the entry of t in the time index, as of now. It ends
// the retention of a task where the finished index does not, and takes a task
// with an absolute deadline out at that deadline. No other task needs it.
func (d *DB) stageTimeEntry(b *pebbledb.Batch, t *domain.Task, now time.Time) error {
	if t.ExpiresAt == nil && d.indexesRetention() {
		return nil
	}
	return b.Set(KeyTTLIndex(taskTTLScore(t, now.Add(taskRetention)), t.ID), nil, nil)
}

// ---------- the queues ----------

// finishedQueues returns the queues that have finished tasks. It seeks from
// queue to queue, so what waits in them costs nothing.
func (d *DB) finishedQueues(ctx context.Context, old []domain.Command) ([]queueEntries, error) {
	commands, err := d.commands(old)
	if err != nil {
		return nil, err
	}
	it, err := d.Iter([]byte(pQueue), prefixUpper([]byte(pQueue)))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var queues []queueEntries
	for _, cmd := range commands {
		for _, tenantID := range namesBelow(it, string(cmd)+"/") {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			queue := d.entriesOf(cmd, tenantID, queuekey.Finished)
			if lower, upper := queue.bounds(); it.SeekGE(lower) && bytes.Compare(it.Key(), upper) < 0 {
				queues = append(queues, queue)
			}
		}
	}
	return queues, it.Error()
}

// commands returns the commands in the queue index. No seek finds one with a
// slash in its name, so the caller has to know those: old is a list that
// oldCommands returned.
func (d *DB) commands(old []domain.Command) ([]domain.Command, error) {
	it, err := d.Iter([]byte(pQueue), prefixUpper([]byte(pQueue)))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	commands := slices.Clone(old)
	for _, name := range namesBelow(it, "") {
		commands = append(commands, domain.Command(name))
	}
	return commands, it.Error()
}

// namesBelow returns the names that follow "codeq/q/<path>" in the keys of the
// index, each up to the next slash: the commands for an empty path, and the
// tenants of a command for "<command>/". Some of them only begin the name of an
// old command and are nothing by themselves.
func namesBelow(it *pebbledb.Iterator, path string) []string {
	prefix := []byte(pQueue + path)
	var names []string
	for valid := it.SeekGE(prefix); valid && bytes.HasPrefix(it.Key(), prefix); {
		name, _, more := bytes.Cut(it.Key()[len(prefix):], []byte{'/'})
		if !more { // the ID of a task
			valid = it.Next()
			continue
		}
		names = append(names, string(name))
		valid = it.SeekGE(append(append(bytes.Clone(prefix), name...), '/'+1))
	}
	return names
}

// ---------- what is over ----------

// finishedPart is a part of the finished tasks of a queue: the failed ones, or the
// others. The policy of the queue keeps all the tasks of a part for the same time.
type finishedPart struct {
	queue  queueEntries
	failed bool
}

// partsOf returns both parts of a queue.
func partsOf(queue queueEntries) []finishedPart {
	return []finishedPart{{queue: queue}, {queue: queue, failed: true}}
}

// overdue is what has been kept long enough of a part: its tasks among the entries
// from start to end.
type overdue struct {
	finishedPart
	keep       time.Duration
	start, end []byte
	// looked is how many entries scan has passed, and since from when on the first
	// task that it found should have been gone.
	looked int
	since  time.Time
}

// overdueAt returns what is over at the given time. A task that finished within a
// second is kept through that second of its last day.
func (p finishedPart) overdueAt(policy queuetopic.Policy, at time.Time) overdue {
	keep := time.Duration(policy.RetentionSeconds) * time.Second
	if p.failed {
		keep = time.Duration(policy.DLQRetentionSeconds) * time.Second
	}
	start, _ := p.queue.bounds()
	return overdue{finishedPart: p, keep: keep, start: start, end: append(bytes.Clone(start), be8(unixSeconds(at.Add(-keep)))...)}
}

// left reports whether the part has not been looked at to its end.
func (o *overdue) left() bool { return bytes.Compare(o.start, o.end) < 0 }

// scan returns up to limit entries of the part, the oldest first, and moves its start
// behind what it looked at.
func (o *overdue) scan(limit int) (entries [][]byte, err error) {
	it, err := o.queue.db.Iter(o.start, o.end)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	o.looked = 0
	for valid := it.First(); valid; valid = it.Next() {
		if len(entries) == limit || o.looked == retentionScan {
			o.start = bytes.Clone(it.Key())
			return entries, nil
		}
		o.looked++
		if (string(it.Value()) == string(domain.StatusFailed)) != o.failed {
			continue
		}
		entry, own := o.queue.find(it.Key())
		if !own {
			continue
		}
		if len(entries) == 0 {
			o.since = secondsTime(entry.Order).Add(o.keep)
		}
		entries = append(entries, bytes.Clone(it.Key()))
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	o.start = o.end
	return entries, nil
}

// dropOverdue removes the tasks behind entries of the finished index, with
// everything that belongs to them, in one commit. It returns how many it
// removed. epoch is the leadership in which the caller found the entries.
//
// The tasks are read before their stripes are taken, so nobody waits for the disk
// that they are on. Whatever changes a finished task deletes its entry in the same
// commit. So with all entries still there under the stripes, the tasks are as they
// were read. With one of them gone, all are read again (ADR 0028).
//
// An entry says nothing about the callbacks of its task. They are given up, and sent
// again, while the task stays, so they are read under the stripes.
func (d *DB) dropOverdue(epoch uint64, entries [][]byte) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	b := d.Batch()
	defer b.Close()
	dropped, callbacks, err := d.stageDrops(b, entries)
	if err != nil {
		return 0, err
	}
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = indexedID(entry)
	}
	stripes := d.lockTasks(ids)
	defer stripes.Unlock()
	unchanged, err := d.hasAll(entries)
	if err == nil && !unchanged {
		b.Reset()
		dropped, callbacks, err = d.stageDrops(b, entries)
	}
	if err != nil || dropped == 0 {
		return 0, err
	}
	if err := d.stageForgetFailed(b, callbacks...); err != nil {
		return 0, err
	}
	// Another leader may have changed the tasks since, and this store may not know yet.
	if d.leadershipEpoch() != epoch {
		return 0, &NotLeaderError{}
	}
	return dropped, d.CommitBatch(b)
}

// hasAll reports whether the store has all the keys.
func (d *DB) hasAll(keys [][]byte) (bool, error) {
	for _, key := range keys {
		if there, err := d.Has(key); err != nil || !there {
			return false, err
		}
	}
	return true, nil
}

// stageDrops adds to b the removal of the tasks behind entries of the finished
// index, but not that of their callbacks. It returns how many there were to remove,
// and where those of them that have a webhook have their callbacks.
func (d *DB) stageDrops(b *pebbledb.Batch, entries [][]byte) (dropped int, callbacks [][]byte, err error) {
	for _, entry := range entries {
		task, staged, err := d.stageDrop(b, entry)
		if err != nil {
			return 0, nil, err
		}
		if staged {
			dropped++
		}
		if task != nil && task.Webhook != "" {
			callbacks = append(callbacks, prefixOutboxFailed(task.TenantID, task.ID))
		}
	}
	return dropped, callbacks, nil
}

// stageDrop adds to b the removal of the task behind an entry of the finished
// index. It returns the task, or nil when there is none, and reports whether there
// was something to remove. An entry that is gone belongs to a task that was requeued
// or deleted since the walk found it.
func (d *DB) stageDrop(b *pebbledb.Batch, entry []byte) (task *domain.Task, staged bool, err error) {
	listed, err := d.Has(entry)
	if err != nil || !listed {
		return nil, false, err
	}
	body, err := d.Get(KeyTask(indexedID(entry)))
	if errors.Is(err, ErrNotFound) {
		return nil, true, b.Delete(entry, nil)
	}
	if err != nil {
		return nil, false, err
	}
	task, decoded := decodeTask(body)
	switch {
	case !decoded || task.ExpiresAt != nil:
		return nil, false, nil
	case task.FinishedAt == nil || !bytes.Equal(doneKey(task), entry):
		return nil, true, b.Delete(entry, nil) // the entry of nothing
	}
	return task, true, stageRemovalAlone(b, task)
}

// ---------- the cleanup of a tenant ----------

// cleanupIndexed removes up to limit finished tasks of a tenant that had been
// kept long enough at the given time.
func (r *TaskRepository) cleanupIndexed(ctx context.Context, tenantID string, limit int, at time.Time) (int, error) {
	old, err := r.db.oldCommands()
	if err != nil {
		return 0, err
	}
	commands, err := r.db.commands(old)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, cmd := range commands {
		dropped, err := r.db.cleanupQueue(ctx, r.db.entriesOf(cmd, tenantID, queuekey.Finished), limit-removed, at)
		removed += dropped
		if err != nil || removed >= limit {
			return removed, err
		}
	}
	return removed, nil
}

// cleanupQueue is cleanupIndexed for one queue.
func (d *DB) cleanupQueue(ctx context.Context, queue queueEntries, limit int, at time.Time) (int, error) {
	policy, err := d.policyFor(ctx, domain.Command(queue.command), queue.tenantID)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, part := range partsOf(queue) {
		over := part.overdueAt(policy.Policy, at)
		for over.left() && removed < limit {
			epoch, err := d.currentLeadership(ctx)
			if err != nil {
				return removed, err
			}
			entries, err := over.scan(min(limit-removed, retentionChunk))
			if err != nil {
				return removed, err
			}
			dropped, err := d.dropOverdue(epoch, entries)
			if err != nil {
				return removed, err
			}
			audit.FromContext(ctx).Count(audit.DetailDeleted, dropped)
			removed += dropped
		}
	}
	return removed, nil
}
