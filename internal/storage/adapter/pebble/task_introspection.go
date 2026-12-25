package pebble

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (r *TaskRepository) PendingLength(ctx context.Context, cmd domain.Command) (int64, error) {
	lower, upper := PrefixPendingAllPrios(cmd, "")
	return r.countPrefix(lower, upper)
}

func (r *TaskRepository) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	pendingLow, pendingHigh := PrefixPendingAllPrios(cmd, tenantID)
	pending, err := r.countPrefix(pendingLow, pendingHigh)
	if err != nil {
		return nil, err
	}
	inprogLow, inprogHigh := PrefixInprog(cmd, tenantID)
	inprog, err := r.countPrefix(inprogLow, inprogHigh)
	if err != nil {
		return nil, err
	}
	delayedLow, delayedHigh := PrefixDelayed(cmd, tenantID)
	delayed, err := r.countPrefix(delayedLow, delayedHigh)
	if err != nil {
		return nil, err
	}
	dlqLow, dlqHigh := PrefixDLQ(cmd, tenantID)
	dlq, err := r.countPrefix(dlqLow, dlqHigh)
	if err != nil {
		return nil, err
	}
	return &domain.QueueStats{
		Command:    cmd,
		Ready:      pending,
		InProgress: inprog,
		Delayed:    delayed,
		DLQ:        dlq,
	}, nil
}

// AdminQueues counts the queue entries of one tenant per command and queue.
// Queue keys are ordered by command and then by tenant, so the walk seeks to
// the tenant's entries of each command and skips the rest of that command:
// its cost follows the number of commands and the tenant's own entries, and
// it counts nothing that belongs to another tenant. The labels keep the
// shape of the original Redis keys.
func (r *TaskRepository) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	lower := []byte(pQueue)
	it, err := r.db.Iter(lower, prefixUpper(lower))
	if err != nil {
		return nil, err
	}
	defer it.Close()

	out := make(map[string]any)
	tenant := tenantSeg(tenantID) + "/"
	for valid := it.First(); valid; {
		cmdPrefix, ok := queueCommandPrefix(it.Key())
		if !ok {
			valid = it.Next()
			continue
		}
		tenantPrefix := append(append([]byte(nil), cmdPrefix...), tenant...)
		for valid = it.SeekGE(tenantPrefix); valid && bytes.HasPrefix(it.Key(), tenantPrefix); valid = it.Next() {
			if bucket := bucketLabel(string(it.Key())); bucket != "" {
				// A missing entry reads as the zero count.
				prev, _ := out[bucket].(int64)
				out[bucket] = prev + 1
			}
		}
		valid = it.SeekGE(prefixUpper(cmdPrefix))
	}
	return out, it.Error()
}

// queueCommandPrefix returns the "codeq/q/<cmd>/" prefix of a queue key, as
// a copy the caller may keep while the iterator moves.
func queueCommandPrefix(key []byte) ([]byte, bool) {
	if !bytes.HasPrefix(key, []byte(pQueue)) {
		return nil, false
	}
	end := bytes.IndexByte(key[len(pQueue):], '/')
	if end <= 0 {
		return nil, false
	}
	return append([]byte(nil), key[:len(pQueue)+end+1]...), true
}

// bucketLabel converts a queue key into the same string the Redis backend
// publishes (e.g., "codeq:q:generate_master:pending:0"). Pending entries
// expose the priority; other queues collapse to type.
func bucketLabel(k string) string {
	// k = codeq/q/<cmd>/<tenant>/<type>/...
	if !strings.HasPrefix(k, pQueue) {
		return ""
	}
	rest := k[len(pQueue):]
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 4 {
		return ""
	}
	cmd, tenant, typ := parts[0], parts[1], parts[2]
	label := "codeq:q:" + cmd
	if tenant != emptyTenant {
		label += ":" + tenant
	}
	switch typ {
	case "pending":
		if len(parts) >= 4 && len(parts[3]) >= 1 {
			label += ":pending:" + strconv.Itoa(int(parts[3][0]))
		}
	case "inprog", "delayed", "dlq":
		label += ":" + typ
	default:
		return ""
	}
	return label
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
	for valid := it.First(); valid; valid = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if label := entryLabel(it.Key()); label != "" {
			prev, _ := out[label].(int64)
			out[label] = prev + 1
		}
	}
	return out, it.Error()
}

// queueTails is what an entry of each queue has between the name of its queue
// and its task ID, in bytes. See the key layout in keys.go.
var queueTails = []struct {
	seg, label string
	size       int
	priority   bool // the tail starts with the priority, which is in the label
}{
	{seg: segPending, label: ":pending:", size: 1 + 1 + 8 + 1, priority: true}, // priority, '/', sequence number, '/'
	{seg: segDelayed, label: ":delayed", size: 8 + 1},                          // score, '/'
	{seg: segInprog, label: ":inprog"},
	{seg: segDLQ, label: ":dlq"},
}

// entryLabel is bucketLabel for a key of any tenant. It reads the key from its
// end, where every part has a fixed shape and a tenant holds no '/'. What is
// left is the command, which may hold one when it was stored before new
// commands had to pass domain.ValidCommand.
func entryLabel(key []byte) string {
	entry, isQueue := bytes.CutPrefix(key, []byte(pQueue))
	if !isQueue {
		return ""
	}
	entry = entry[:bytes.LastIndexByte(entry, '/')+1] // without the task ID
	for _, queue := range queueTails {
		at := len(entry) - queue.size - len(queue.seg)
		if at < 0 || !bytes.HasPrefix(entry[at:], []byte(queue.seg)) {
			continue
		}
		cmd, tenantID, ok := queueOf(entry[:at])
		if !ok {
			continue
		}
		label := "codeq:q:" + string(cmd)
		if tenantID != "" {
			label += ":" + tenantID
		}
		label += queue.label
		if queue.priority {
			label += strconv.Itoa(int(entry[at+len(queue.seg)]))
		}
		return label
	}
	return ""
}

func (r *TaskRepository) countPrefix(lower, upper []byte) (int64, error) {
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return 0, err
	}
	defer it.Close()
	var n int64
	for valid := it.First(); valid; valid = it.Next() {
		n++
	}
	return n, nil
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
// with it only when the task is already terminal (completed or failed).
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
		if task.Status != domain.StatusCompleted && task.Status != domain.StatusFailed {
			continue
		}
		if err := b.Delete(KeyTask(hit.id), nil); err != nil {
			return 0, err
		}
		// The result belongs to the reaped body. Keeping it leaked one
		// record per completed task forever and handed it to a later
		// task that reuses the ID (ADR-0008) before its own result.
		if err := b.Delete(KeyResult(hit.id), nil); err != nil {
			return 0, err
		}
		if err := dropDeadLetterEntry(b, &task); err != nil {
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
