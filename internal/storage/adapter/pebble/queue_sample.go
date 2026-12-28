package pebble

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// QueueSample is what the metrics say about the queues of one shard.
type QueueSample struct {
	Queues []metrics.Queue
	// leadership is the one in which the sample was taken (shardCount.current).
	leadership uint64
}

// SampleQueues returns the state of every queue that has a task in this shard, and
// of every paused one if the shard has their records. The sample is empty on a node
// that does not lead the shard, or has yet to count its tasks.
//
// How many tasks there are is known in memory. The store is asked only since when the
// first tasks of a queue wait. So a sample takes the longer the more queues have
// waiting tasks, however many tasks that are.
func (r *TaskRepository) SampleQueues() (QueueSample, error) {
	sample := QueueSample{leadership: r.db.waiting.current()}
	if sample.leadership == 0 {
		return sample, nil
	}
	heads, err := r.db.openQueueHeads(r.now())
	if err != nil {
		return sample, fmt.Errorf("sample the queues: %w", err)
	}
	defer heads.close()
	for ref, q := range r.queuesInMemory() {
		if q.OldestReady, err = heads.age(ref, q); err != nil {
			return sample, fmt.Errorf("sample the queue %q: %w", ref.cmd, err)
		}
		sample.Queues = append(sample.Queues, *q)
	}
	return sample, nil
}

// Describes reports whether the sample is of the present: this node leads the shard,
// and has not lost it since. It reads nothing but memory.
func (r *TaskRepository) Describes(sample QueueSample) bool {
	return sample.leadership != 0 && sample.leadership == r.db.waiting.current()
}

// queuesInMemory returns the queues of the shard with all that is known of them
// without the store.
func (r *TaskRepository) queuesInMemory() map[queueRef]*metrics.Queue {
	queues := map[queueRef]*metrics.Queue{}
	of := func(ref queueRef) *metrics.Queue {
		if queues[ref] == nil {
			queues[ref] = &metrics.Queue{Command: commandLabel(ref), Tenant: ref.tenantID()}
		}
		return queues[ref]
	}
	for ref, n := range r.db.waiting.queues() {
		q := of(ref)
		q.Ready, q.Delayed, q.DeadLetters = n.Ready, n.Delayed, n.DeadLetters
	}
	for ref, n := range r.leases.queues() {
		of(ref).InProgress = n
	}
	for ref := range r.db.pausedHere().all() {
		of(ref).Paused = true
	}
	return queues
}

// commandLabel returns the command of a queue as the metrics have it.
func commandLabel(ref queueRef) string {
	if label, known := metrics.CommandOf(string(ref.cmd)); known {
		return label
	}
	return string(ref.cmd) // a paused queue may never have had a task
}

// queueHeads reads the tasks at the head of the queues, all of them at one moment.
type queueHeads struct {
	db   *DB
	snap *pebbledb.Snapshot
	it   *pebbledb.Iterator
	now  time.Time
}

func (d *DB) openQueueHeads(now time.Time) (*queueHeads, error) {
	snap, err := d.snapshot()
	if err != nil {
		return nil, err
	}
	it, err := snap.NewIter(nil)
	if err != nil {
		return nil, errors.Join(err, snap.Close())
	}
	return &queueHeads{db: d, snap: snap, it: it, now: now}, nil
}

func (h *queueHeads) close() {
	_ = h.it.Close()
	_ = h.snap.Close()
}

// age returns how long the task of a queue that waits longest has been ready. It is
// zero in a paused queue, whose tasks wait for an administrator and not for a worker.
func (h *queueHeads) age(ref queueRef, q *metrics.Queue) (time.Duration, error) {
	if h.db.queuePause(ref.cmd, ref.tenant).Paused {
		return 0, nil
	}
	since := h.now
	if q.Ready > 0 {
		if err := h.readySince(ref, &since); err != nil {
			return 0, err
		}
	}
	if q.Delayed > 0 {
		if err := h.dueSince(ref, &since); err != nil {
			return 0, err
		}
	}
	return h.now.Sub(since), nil
}

// maxLooks bounds the tasks that one look at a queue reads before it settles for what
// it has found.
const maxLooks = 8

// readySince moves since back to when the oldest ready task of a queue became ready.
//
// The tasks of a priority lie in the order in which they became ready, so the first
// one tells. But a task with a concurrency key can come back to the place it had (ADR
// 0021), and then those behind it may have waited longer.
func (h *queueHeads) readySince(ref queueRef, since *time.Time) error {
	queue := h.db.entriesOf(ref.cmd, ref.tenant, domain.QueueStateReady)
	lower, _ := queue.bounds()
	h.it.SetBounds(lower, append(bytes.Clone(lower), coretask.MaxPriority+1))
	looks := 0
	for valid := h.it.First(); valid; {
		entry, ok := queue.find(h.it.Key())
		if !ok {
			valid = h.it.Next()
			continue
		}
		task, err := h.task(entry)
		if err != nil {
			return err
		}
		waits := task != nil && task.Status == domain.StatusPending
		if waits {
			*since = earlier(*since, task.UpdatedAt)
		}
		if looks++; looks < maxLooks && (!waits || readNote(h.it.Value()).key != "") {
			valid = h.it.Next()
			continue
		}
		looks = 0
		_, nextPriority := PrefixPendingPrio(ref.cmd, ref.tenant, entry.Priority)
		valid = h.it.SeekGE(nextPriority)
	}
	return h.it.Error()
}

// dueSince moves since back to when the first delayed task of a queue was due. Such a
// task becomes ready when a worker asks for one, so it waits like a ready one.
func (h *queueHeads) dueSince(ref queueRef, since *time.Time) error {
	queue := h.db.entriesOf(ref.cmd, ref.tenant, domain.QueueStateDelayed)
	h.it.SetBounds(PrefixDelayedUpTo(ref.cmd, ref.tenant, unixSeconds(h.now)))
	for valid, looks := h.it.First(), 0; valid && looks < maxLooks; valid = h.it.Next() {
		entry, ok := queue.find(h.it.Key())
		if !ok {
			continue
		}
		looks++
		task, err := h.task(entry)
		if err != nil {
			return err
		}
		if task != nil && coretask.AwaitsDelayedMove(task) {
			*since = earlier(*since, secondsTime(entry.Order))
			return nil
		}
	}
	return h.it.Error()
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// task returns the task of an entry. It is nil when the entry leads to none of its
// queue; a claim or a sweep removes such an entry.
func (h *queueHeads) task(entry queuekey.Entry) (*domain.Task, error) {
	body, closer, err := h.snap.Get(KeyTask(string(entry.ID)))
	if errors.Is(err, pebbledb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	task, ok := decodeTask(body)
	if !ok || !inQueue(task, domain.Command(entry.Command), string(entry.Tenant)) {
		return nil, nil
	}
	return task, nil
}
