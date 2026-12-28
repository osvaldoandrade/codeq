package pebble

import (
	"cmp"
	"context"
	"encoding/base64"
	"maps"
	"slices"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ListQueues returns a page of the queues that have a task or are paused, in the
// order of their tenants and then of their commands. Each one is what QueueStats
// says about it, with the command as the keys spell it, in lower case.
func (r *TaskRepository) ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	return listQueues(ctx, []*TaskRepository{r}, query)
}

// ListQueues lists the queues of all shards. A queue is in the list once, however
// many shards have a task of it.
func (s *ShardedTaskRepository) ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	return listQueues(ctx, s.shards, query)
}

// listQueues collects the names of all queues that can be on this page or a later
// one, and counts the tasks of those on this page only.
func listQueues(ctx context.Context, shards []*TaskRepository, query domain.QueueQuery) (*domain.QueuePage, error) {
	after, err := queueOfCursor(query)
	if err != nil {
		return nil, err
	}
	refs, err := queuesAfter(ctx, shards, query, after)
	if err != nil {
		return nil, err
	}
	counter, err := openQueueCounter(shards)
	if err != nil {
		return nil, err
	}
	defer counter.Close()
	page, last := &domain.QueuePage{Queues: []domain.QueueStats{}}, after
	for _, ref := range refs {
		if len(page.Queues) == query.Limit {
			page.NextCursor = last.cursor()
			break
		}
		last = ref
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats, err := counter.stats(ctx, ref.cmd, ref.tenantID())
		if err != nil {
			return nil, err
		}
		if !isListed(stats) {
			continue // another tenant has the command, or the last task is gone by now
		}
		if query.AllTenants {
			stats.TenantID = ref.tenantID()
		}
		page.Queues = append(page.Queues, *stats)
	}
	return page, nil
}

// isListed reports whether a queue is in the list: it has a task or is paused.
func isListed(stats *domain.QueueStats) bool {
	return stats.Paused || stats.Ready+stats.Delayed+stats.InProgress+stats.DLQ > 0
}

// queuesAfter returns the queues of findQueues that come after one of them, in their
// order. They cost a few looks at each queue. The keys lie in the order of the
// commands, whatever the tenant is, and an old command with a slash lies elsewhere, so
// there is no key to go on from.
func queuesAfter(ctx context.Context, shards []*TaskRepository, query domain.QueueQuery, after queueRef) ([]queueRef, error) {
	refs := map[queueRef]struct{}{}
	for _, shard := range shards {
		if err := shard.findQueues(ctx, query, func(ref queueRef) {
			if compareQueues(ref, after) > 0 {
				refs[ref] = struct{}{}
			}
		}); err != nil {
			return nil, err
		}
	}
	return slices.SortedFunc(maps.Keys(refs), compareQueues), nil
}

// findQueues calls found with the queues of this shard that query asks for: every
// one that has a task or is paused, and maybe some others. A queue can come up more
// than once.
func (r *TaskRepository) findQueues(ctx context.Context, query domain.QueueQuery, found func(queueRef)) error {
	for ref := range r.db.pausedHere().all() {
		if query.AllTenants || ref.tenantID() == query.TenantID {
			found(ref)
		}
	}
	if query.AllTenants {
		return r.db.eachQueue(func(entry queuekey.Entry) error {
			if entry.State != queuekey.Finished {
				found(refOf(domain.Command(entry.Command), string(entry.Tenant)))
			}
			return ctx.Err()
		})
	}
	old, err := r.db.oldCommands()
	if err != nil {
		return err
	}
	for _, cmd := range old {
		found(refOf(cmd, query.TenantID))
	}
	return r.db.eachPlainCommand(ctx, query.TenantID, func(entry queuekey.Entry) bool {
		if entry.State == queuekey.Finished {
			return true
		}
		found(refOf(domain.Command(entry.Command), query.TenantID))
		return false
	})
}

// compareQueues puts the queues in the order of their tenants and then of their
// commands. The zero queueRef comes before all of them.
func compareQueues(a, b queueRef) int {
	return cmp.Or(strings.Compare(a.tenantID(), b.tenantID()), strings.Compare(string(a.cmd), string(b.cmd)))
}

// cursor is the cursor of a page that ends with the queue.
func (ref queueRef) cursor() string { return base64.RawURLEncoding.EncodeToString([]byte(ref.name())) }

// queueOfCursor returns the last queue of the page before, or the zero queueRef for
// the first page. It refuses what is no cursor of the listing: the one of a single
// tenant has none with another tenant.
func queueOfCursor(query domain.QueueQuery) (queueRef, error) {
	if query.Cursor == "" {
		return queueRef{}, nil
	}
	name, err := base64.RawURLEncoding.DecodeString(query.Cursor)
	last, ok := refOfName(string(name))
	if err != nil || !ok || last.tenant == "" || !query.AllTenants && last.tenant != tenantSeg(query.TenantID) {
		return queueRef{}, domain.ErrInvalidCursor
	}
	return last, nil
}
