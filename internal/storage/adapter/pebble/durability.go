package pebble

import (
	"context"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A repeated create gets the task of the first one as a receipt. For a task with an
// absolute deadline that has to be a durable one, and that the store has the task does
// not say so: a commit whose sync has failed may have left it in the memory of this node
// only. A later commit that succeeds proves that everything before it lasts.

// fence makes such a commit, on the disk or through Raft. It changes nothing.
func (r *TaskRepository) fence(ctx context.Context) error {
	if !r.db.DurableWrites() {
		return errExpiryNotDurable
	}
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	b := r.db.Batch()
	defer b.Close()
	if err := b.LogData([]byte("codeq:absolute-expiry-replay"), nil); err != nil {
		return err
	}
	return r.db.CommitBatch(b)
}

// receipt returns a task for a repeated create, after a commit has proved that it lasts.
// The first create has told no worker of the task if its commit failed, so receipt does.
func (r *TaskRepository) receipt(ctx context.Context, id string) (*domain.Task, error) {
	current, err := r.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.Status == domain.StatusPending && current.LastKnownLocation == domain.LocationPending {
		priority := coretask.NormalizePriority(current.Priority)
		lo, hi := PrefixPendingPrio(current.Command, current.TenantID, priority)
		key, err := r.findIndexEntry(lo, hi, current.ID)
		if err != nil {
			return nil, err
		}
		if key != nil {
			r.republish(current, beUint64(key[len(lo):]))
		}
	}
	return current, nil
}

// DurableWrites verifies the local persistence setting and replication owner.
// Every Raft member must run the same durable setting before opt-in activation.
func (d *DB) DurableWrites() bool {
	if !d.writer.Durable() {
		return false
	}
	if d.repl == nil {
		return true
	}
	owner, ok := d.repl.(interface{ DurableWrites() bool })
	return ok && owner.DurableWrites()
}
