package pebble

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
)

// CleanupFinished removes up to limit finished tasks of one tenant whose
// retention had ended at `before`, with everything that belongs to them. It is
// the cleanup a tenant may ask for. The queue of a task says when its retention
// ends (cleanupIndexed).
//
// Everything else stays: a task of another tenant, a task that is still pending
// or in progress, and every task with an absolute deadline, which retires only
// through its own accounting. Those belong to the background reaper, whose
// sweep across tenants (CleanupExpired, Reaper.ttlSweep) this method never runs.
func (r *TaskRepository) CleanupFinished(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}
	// The action counts what it removes, also when that is nothing: a cleanup
	// that found nothing has nothing to tell.
	audit.FromContext(ctx).Count(audit.DetailDeleted, 0)
	return r.cleanupIndexed(ctx, tenantID, limit, before)
}
