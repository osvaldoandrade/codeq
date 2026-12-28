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
	// retentionBudget bounds the time of one walk of the reaper. A walk that
	// runs out of it goes on with the next tick where it stopped.
	retentionBudget = 10 * time.Second
	// retentionRestart is how long a walk trusts what it remembers. The next
	// one then looks at everything again. That is one pass over the entries
	// of tasks that are still kept, and one to find the old commands.
	retentionRestart = time.Hour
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

// overdue is the part of the finished tasks of a queue in which the ones of one
// kind have been kept long enough.
type overdue struct {
	queue      queueEntries
	failed     bool
	start, end []byte
}

// overdueAt returns what is over at the given time, for the failed tasks of a
// queue and for the others. A task that finished within a second is kept
// through that second of its last day.
func overdueAt(queue queueEntries, policy queuetopic.Policy, at time.Time) []overdue {
	start, _ := queue.bounds()
	before := func(keepSeconds int) []byte {
		until := unixSeconds(at.Add(-time.Duration(keepSeconds) * time.Second))
		return append(bytes.Clone(start), be8(until)...)
	}
	return []overdue{
		{queue: queue, start: start, end: before(policy.RetentionSeconds)},
		{queue: queue, start: start, end: before(policy.DLQRetentionSeconds), failed: true},
	}
}

// left reports whether the part has not been looked at to its end.
func (o *overdue) left() bool { return bytes.Compare(o.start, o.end) < 0 }

// drop removes up to limit tasks of the part and moves its start behind them.
func (o *overdue) drop(limit int) (int, error) {
	entries, rest, err := o.scan(limit)
	if err != nil {
		return 0, err
	}
	dropped, err := o.queue.db.dropOverdue(entries)
	if err == nil {
		o.start = rest
	}
	return dropped, err
}

// scan returns up to limit entries of the part and where to go on.
func (o *overdue) scan(limit int) (entries [][]byte, rest []byte, err error) {
	it, err := o.queue.db.Iter(o.start, o.end)
	if err != nil {
		return nil, nil, err
	}
	defer it.Close()
	looked := 0
	for valid := it.First(); valid; valid = it.Next() {
		if len(entries) == limit || looked == retentionScan {
			return entries, bytes.Clone(it.Key()), nil
		}
		looked++
		if (string(it.Value()) == string(domain.StatusFailed)) != o.failed {
			continue
		}
		if _, own := o.queue.find(it.Key()); own {
			entries = append(entries, bytes.Clone(it.Key()))
		}
	}
	return entries, o.end, it.Error()
}

// dropOverdue removes the tasks behind entries of the finished index, with
// everything that belongs to them, in one commit. It returns how many it
// removed. The caller has passed the leader gate.
func (d *DB) dropOverdue(entries [][]byte) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = indexedID(entry)
	}
	stripes := d.lockTasks(ids)
	defer stripes.Unlock()
	b := d.Batch()
	defer b.Close()
	dropped := 0
	for i, entry := range entries {
		staged, err := d.stageDrop(b, entry, ids[i])
		if err != nil {
			return 0, err
		}
		if staged {
			dropped++
		}
	}
	if dropped == 0 {
		return 0, nil
	}
	return dropped, d.CommitBatch(b)
}

// stageDrop adds to b the removal of the task behind an entry of the finished
// index and reports whether there was something to remove. An entry that is
// gone belongs to a task that was requeued or deleted since the walk found it.
func (d *DB) stageDrop(b *pebbledb.Batch, entry []byte, id string) (bool, error) {
	listed, err := d.Has(entry)
	if err != nil || !listed {
		return false, err
	}
	body, err := d.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return true, b.Delete(entry, nil)
	}
	if err != nil {
		return false, err
	}
	task, decoded := decodeTask(body)
	switch {
	case !decoded || task.ExpiresAt != nil:
		return false, nil
	case task.FinishedAt == nil || !bytes.Equal(doneKey(task), entry):
		return true, b.Delete(entry, nil) // the entry of nothing
	}
	return true, d.stageRemoval(b, task)
}

// ---------- the walk of the reaper ----------

// retentionWalk goes through the finished index of one queue after the other
// and removes what has been kept long enough. Only the goroutine of its loop
// uses it.
type retentionWalk struct {
	db     *DB
	budget time.Duration
	// queues are the ones it still has to look at in this round. A walk that
	// runs out of time leaves the rest to the next one.
	queues []queueEntries
	// reached is, by queue and kind, how far the walk has come: the tasks of
	// that kind before it are gone. Without it every walk would pass all the
	// failed tasks of two weeks to find the completed ones of a day.
	reached map[string][]byte
	// old are the commands that no seek finds.
	old []domain.Command
	// begun is when reached was empty, and epoch the leadership of then.
	// Another leader finishes tasks by its own clock, which can be behind.
	begun time.Time
	epoch uint64
}

func newRetentionWalk(db *DB) *retentionWalk {
	return &retentionWalk{db: db, budget: retentionBudget}
}

// run removes the tasks whose time is over at now.
func (w *retentionWalk) run(ctx context.Context, now time.Time) (sweepResult, error) {
	if !w.db.indexesRetention() {
		return sweepResult{}, nil
	}
	if err := w.begin(ctx, now); err != nil {
		return sweepResult{}, err
	}
	stop := time.Now().Add(w.budget)
	removed := 0
	for len(w.queues) > 0 {
		n, whole, err := w.queue(ctx, w.queues[0], now, stop)
		removed += n
		if whole || err != nil {
			// The next round tries a queue that failed again. Until then it
			// must not hold up the ones behind it.
			w.queues = w.queues[1:]
		}
		if !whole {
			return sweepResult{due: removed, done: removed}, err
		}
	}
	return sweepResult{due: removed, done: removed}, nil
}

// begin starts a round, unless the last walk left queues to look at. When it is
// time to, or under another leader, the walk forgets how far it came.
func (w *retentionWalk) begin(ctx context.Context, now time.Time) error {
	epoch := w.db.leadershipEpoch()
	if w.reached == nil || epoch != w.epoch || now.Sub(w.begun) >= retentionRestart {
		old, err := w.db.oldCommands()
		if err != nil {
			return err
		}
		w.reached, w.old, w.begun, w.epoch = map[string][]byte{}, old, now, epoch
	}
	if len(w.queues) > 0 {
		return nil
	}
	queues, err := w.db.finishedQueues(ctx, w.old)
	w.queues = queues
	return err
}

// queue removes what is over in one queue. It reports false when the time was up
// before it had looked at everything. It looks at the clock after each chunk,
// so every walk gets something done.
func (w *retentionWalk) queue(ctx context.Context, queue queueEntries, now, stop time.Time) (removed int, whole bool, err error) {
	policy, err := w.db.policyFor(ctx, domain.Command(queue.command), queue.tenantID)
	if err != nil {
		return 0, false, err
	}
	for _, part := range overdueAt(queue, policy.Policy, now) {
		key := string(part.start)
		if part.failed {
			key += string(domain.StatusFailed)
		}
		if reached := w.reached[key]; reached != nil {
			part.start = reached
		}
		for part.left() {
			n, err := part.drop(retentionChunk)
			if err != nil {
				return removed, false, err
			}
			removed += n
			w.reached[key] = part.start
			if err := ctx.Err(); err != nil || time.Now().After(stop) {
				return removed, false, err
			}
		}
	}
	return removed, true, nil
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
	for _, part := range overdueAt(queue, policy.Policy, at) {
		for part.left() && removed < limit {
			if err := ctx.Err(); err != nil {
				return removed, err
			}
			dropped, err := part.drop(min(limit-removed, retentionChunk))
			if err != nil {
				return removed, err
			}
			audit.FromContext(ctx).Count(audit.DetailDeleted, dropped)
			removed += dropped
		}
	}
	return removed, nil
}
