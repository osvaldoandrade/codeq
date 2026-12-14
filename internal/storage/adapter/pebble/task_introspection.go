package pebble

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"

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

func (r *TaskRepository) AdminQueues(ctx context.Context) (map[string]any, error) {
	// Walk every queue prefix under codeq/q/ and aggregate counts. Output
	// shape mirrors the Redis flat-map for compatibility with the admin UI.
	lower := []byte(pQueue)
	upper := prefixUpper(lower)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()

	out := make(map[string]any)
	for valid := it.First(); valid; valid = it.Next() {
		k := string(it.Key())
		// Reduce to "<cmd>/<tenant>/<queue_type>" granularity for the count map.
		bucket := bucketLabel(k)
		if bucket == "" {
			continue
		}
		// First sighting of bucket: zero value of `any` is nil, so a
		// blind `.(int64)` panics. The Redis path produces flat int64
		// counts so we mirror that.
		prev, _ := out[bucket].(int64)
		out[bucket] = prev + 1
	}
	return out, nil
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
			label += ":pending:" + fmt.Sprintf("%d", int(parts[3][0]))
		}
	case "inprog", "delayed", "dlq":
		label += ":" + typ
	default:
		return ""
	}
	return label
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
// keeps the body; only the due index entry is removed.
func (r *TaskRepository) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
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

// dropExpiredBodies removes a due TTL index entry. The task body goes
// with it only when the task is already terminal (completed or failed).
func dropExpiredBodies(db *DB, hits []ttlHit) (int, error) {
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
