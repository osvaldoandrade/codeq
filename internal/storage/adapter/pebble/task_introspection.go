package pebble

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (r *TaskRepository) PendingLength(ctx context.Context, cmd domain.Command) (int64, error) {
	return r.db.entriesOf(cmd, "", domain.QueueStateReady).count()
}

// QueueStats counts the tasks of a queue by state and, on the node that
// dispatches them, says how many workers hold and may hold.
func (r *TaskRepository) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	return queueStats(ctx, []*TaskRepository{r}, cmd, tenantID)
}

// queueStats is QueueStats over the shards of a store.
func queueStats(ctx context.Context, shards []*TaskRepository, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	counter, err := openQueueCounter(shards)
	if err != nil {
		return nil, err
	}
	defer counter.Close()
	return counter.stats(ctx, cmd, tenantID)
}

// queueCounter counts the tasks of queues in the shards of a store. In one shard, all
// its counts are of the moment at which it was opened.
type queueCounter struct {
	shards []*TaskRepository
	its    []*pebbledb.Iterator // one for each shard
}

func openQueueCounter(shards []*TaskRepository) (*queueCounter, error) {
	c := &queueCounter{shards: shards}
	for _, shard := range shards {
		it, err := shard.db.Iter(nil, nil)
		if err != nil {
			c.Close()
			return nil, err
		}
		c.its = append(c.its, it)
	}
	return c, nil
}

func (c *queueCounter) Close() {
	for _, it := range c.its {
		_ = it.Close()
	}
}

func (c *queueCounter) stats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	// The shards share one set of paused queues.
	stats := &domain.QueueStats{Command: cmd, QueuePause: c.shards[0].db.queuePause(cmd, tenantID)}
	counts := map[domain.QueueState]*int64{
		domain.QueueStateReady: &stats.Ready, domain.QueueStateInProgress: &stats.InProgress,
		domain.QueueStateDelayed: &stats.Delayed, domain.QueueStateDLQ: &stats.DLQ,
	}
	var ready [coretask.MaxPriority + 1]int64
	for i, shard := range c.shards {
		if err := shard.db.eachQueuedBy(c.its[i], cmd, tenantID, func(entry queuekey.Entry) {
			*counts[entry.State]++
			if entry.State == domain.QueueStateReady {
				ready[entry.Priority]++
			}
		}); err != nil {
			return nil, err
		}
	}
	for priority, count := range slices.Backward(ready[:]) {
		if count > 0 {
			stats.ReadyByPriority = append(stats.ReadyByPriority, domain.PriorityCount{Priority: priority, Count: count})
		}
	}
	var err error
	stats.DispatchStats, err = dispatchStats(ctx, c.shards, cmd, tenantID, stats.Ready)
	return stats, err
}

// AdminQueues counts the queue entries of one tenant per command and queue.
// Queue keys are ordered by command and then by tenant, so the walk seeks to
// the tenant's entries of each command and skips the rest of that command:
// its cost follows the number of commands and the tenant's own entries, and
// it counts nothing that belongs to another tenant. The queues of an old
// command with a slash lie elsewhere and are looked up by its name. The labels
// keep the shape of the original Redis keys.
//
// The paused queues are in the list too (addPaused).
func (r *TaskRepository) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	out := make(map[string]any)
	r.addPaused(out, func(ref queueRef) bool { return ref.tenantID() == tenantID })
	if err := r.db.eachPlainCommand(ctx, tenantID, func(entry queuekey.Entry) bool { countIn(out, entry); return true }); err != nil {
		return nil, err
	}
	old, err := r.db.oldCommands()
	if err != nil {
		return nil, err
	}
	for _, cmd := range old {
		if err := r.db.eachQueued(cmd, tenantID, func(entry queuekey.Entry) { countIn(out, entry) }); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AdminQueuesAllTenants counts the queue entries of every tenant, with the
// labels of AdminQueues. It reads every entry of the store, so it is for the
// view of an operator and stops when nobody waits for it any more.
func (r *TaskRepository) AdminQueuesAllTenants(ctx context.Context) (map[string]any, error) {
	lower := []byte(pQueue)
	it, err := r.db.Iter(lower, prefixUpper(lower))
	if err != nil {
		return nil, err
	}
	defer it.Close()

	out := make(map[string]any)
	r.addPaused(out, func(queueRef) bool { return true })
	var entry queuekey.Entry
	for valid := it.First(); valid; valid = past(it, entry) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ok bool
		if entry, ok = r.db.entryOf(it.Key()); ok {
			countIn(out, entry)
		}
	}
	return out, it.Error()
}

// addPaused adds each paused queue that wanted takes, as a label with the number 1.
// The shard with the records of the paused queues does this for all shards. A queue
// without a task has no other label.
func (r *TaskRepository) addPaused(counts map[string]any, wanted func(queueRef) bool) {
	for ref := range r.db.pausedHere().all() {
		if wanted(ref) {
			counts[queueLabel(string(ref.cmd), ref.tenantID())+":paused"] = int64(1)
		}
	}
}

// countIn adds one to the count of the entry's queue. A finished task is in
// none.
func countIn(counts map[string]any, entry queuekey.Entry) {
	if entry.State == queuekey.Finished {
		return
	}
	label := entryLabel(entry)
	// A missing count reads as zero.
	prev, _ := counts[label].(int64)
	counts[label] = prev + 1
}

func queueLabel(command, tenantID string) string {
	if tenantID == "" {
		return "codeq:q:" + command
	}
	return "codeq:q:" + command + ":" + tenantID
}

// entryLabel names the queue of an entry as the Redis backend did, for example
// "codeq:q:generate_master:acme:pending:0". Ready entries show their priority.
func entryLabel(entry queuekey.Entry) string {
	label := queueLabel(string(entry.Command), string(entry.Tenant))
	switch entry.State {
	case domain.QueueStateReady:
		return label + ":pending:" + strconv.Itoa(entry.Priority)
	case domain.QueueStateDelayed:
		return label + ":delayed"
	case domain.QueueStateInProgress:
		return label + ":inprog"
	case domain.QueueStateDLQ:
		return label + ":dlq"
	default:
		return label
	}
}

// CleanupExpired sweeps the ttl_index for entries older than `before`.
// A terminal task loses its body. A task still pending or in progress
// keeps the body; only the due index entry is removed. The sweep judges each
// task by its body, so it starts behind the leader gate: an ID the previous
// leader had reused for a new task would otherwise look finished here.
//
// It is the retention sweep across tenants, the synchronous form of the
// reaper's ttlSweep. No request path calls it: a tenant's own cleanup is
// CleanupFinished.
func (r *TaskRepository) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}
	absoluteRemoved, err := r.db.sweepAbsolute(ctx, limit)
	if err != nil {
		return 0, err
	}
	lower, _ := PrefixTTL()
	_, upperFull := PrefixTTL()
	upper := make([]byte, 0, len(pTTL)+8)
	upper = append(upper, pTTL...)
	upper = append(upper, be8(unixSeconds(before)+1)...)
	if string(upper) > string(upperFull) {
		upper = upperFull
	}
	hits, err := collectTTLHits(r.db, lower, upper, limit)
	if err != nil || len(hits) == 0 {
		return absoluteRemoved, err
	}
	n, err := dropExpiredBodies(r.db, hits)
	return absoluteRemoved + n, err
}

type ttlHit struct {
	key []byte
	id  string
}

func collectTTLHits(db *DB, lower, upper []byte, limit int) ([]ttlHit, error) {
	it, err := db.Iter(lower, upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	hits := make([]ttlHit, 0, limit)
	for valid := it.First(); valid && len(hits) < limit; valid = it.Next() {
		k := append([]byte(nil), it.Key()...)
		idx := strings.LastIndexByte(string(k), '/')
		if idx < 0 || idx+1 >= len(k) {
			continue
		}
		hits = append(hits, ttlHit{key: k, id: string(k[idx+1:])})
	}
	return hits, nil
}

// dropDeadLetterEntry adds to b the removal of the dead-letter entry of a
// failed task whose body retention removes. An entry without a body can be
// neither listed nor requeued, and the queue would count it forever.
func dropDeadLetterEntry(b *pebbledb.Batch, task *domain.Task) error {
	if task.Status != domain.StatusFailed {
		return nil
	}
	return b.Delete(KeyDLQ(task.Command, task.TenantID, task.ID), nil)
}

// dropExpiredBodies removes a due TTL index entry. The task body goes
// with it only when the task has finished and does not go by the finished index.
func dropExpiredBodies(db *DB, hits []ttlHit) (int, error) {
	ids := make([]string, len(hits))
	for i, hit := range hits {
		ids[i] = hit.id
	}
	stripes := db.lockTasks(ids)
	defer stripes.Unlock()
	b := db.Batch()
	defer b.Close()
	dropped := make([]string, 0, len(hits))
	reaped := make(map[string]struct{}, len(hits))
	// Expired absolute rows retire together in one batch, before the index
	// batch commits, instead of one replicated commit per row.
	var expired []*domain.Task
	var expiredHits []ttlHit
	for _, hit := range hits {
		// A body indexed under two expiry seconds (its writes straddled a
		// second boundary) is reaped once: later hits for it in this pass
		// still read the body the batch is deleting, so they only drop
		// their own index entry.
		if _, done := reaped[hit.id]; done {
			if err := b.Delete(hit.key, nil); err != nil {
				return 0, err
			}
			continue
		}
		body, err := db.Get(KeyTask(hit.id))
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				return 0, err
			}
			if err = b.Delete(hit.key, nil); err != nil {
				return 0, err
			}
			continue
		}
		var task domain.Task
		if uerr := sonic.Unmarshal(body, &task); uerr != nil {
			continue
		}
		if task.ExpiresAt != nil {
			if err = db.checkTaskExpiry(&task); err == nil {
				continue
			} else if !errors.Is(err, domain.ErrTaskExpired) {
				return 0, err
			}
			expired = append(expired, &task)
			expiredHits = append(expiredHits, hit)
			reaped[hit.id] = struct{}{}
			continue
		}
		if err = b.Delete(hit.key, nil); err != nil {
			return 0, err
		}
		if !task.Status.Finished() || task.FinishedAt != nil && db.indexesRetention() {
			continue // it goes on, or it goes by the finished index (retention.go)
		}
		if err := stageRemoval(b, &task); err != nil {
			return 0, err
		}
		dropped = append(dropped, hit.id)
		reaped[hit.id] = struct{}{}
	}
	retired, err := db.purgeAbsoluteRows(expired)
	if err != nil {
		return 0, err
	}
	for i, hit := range expiredHits {
		if !retired[i] {
			continue
		}
		if err := b.Delete(hit.key, nil); err != nil {
			return 0, err
		}
		dropped = append(dropped, hit.id)
	}
	if err := db.CommitBatch(b); err != nil {
		return 0, err
	}
	for _, id := range dropped {
		db.Leases.Delete(id)
	}
	return len(dropped), nil
}
