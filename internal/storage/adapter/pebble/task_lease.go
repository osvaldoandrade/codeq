package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Heartbeat extends the lease workerID holds on a task of tenantID. It reports
// whether somebody has asked to cancel the task, which does not end the lease.
func (r *TaskRepository) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (cancelRequested bool, err error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return false, err
	}
	defer stripe.Unlock()

	now := r.now()
	until := now.Add(time.Duration(extendSeconds) * time.Second).UTC()
	until, err = r.db.limitTaskLease(t, until)
	if err != nil {
		return false, err
	}
	t.LeaseUntil = taskLeaseText(t, until)
	t.UpdatedAt = now
	t.LastKnownLocation = domain.LocationInProgress
	updated, _ := sonic.Marshal(t)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return false, err
	}
	// Phase 6 / M2: KeyLease eliminated; lease lives in memory.
	ttlScore := taskTTLScore(t, now.Add(taskRetention))
	if err := b.Set(KeyTTLIndex(ttlScore, taskID), nil, nil); err != nil {
		return false, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return false, err
	}
	r.leases.Extend(taskID, workerID, tenantID, taskLeaseUnix(until))
	return coretask.CancelRequested(t), nil
}

// lockHeld is the start of every lease-holder operation. It passes the leader
// gate, takes the stripe of the task, reads the task and compares its worker
// last: only workerID of tenantID gets it. The caller unlocks once its change
// is committed; after an error there is nothing to unlock.
func (r *TaskRepository) lockHeld(ctx context.Context, taskID, workerID, tenantID string) (*domain.Task, *sync.Mutex, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, nil, err
	}
	stripe := r.db.lockTask(taskID)
	t, err := r.db.inProgressTask(taskID, tenantID)
	if err == nil && t.WorkerID != workerID {
		err = domain.ErrNotLeaseOwner
	}
	if err != nil {
		stripe.Unlock()
		return nil, nil, err
	}
	return t, stripe, nil
}

// inProgressTask reads the task of a lease-holder operation, whose stripe the
// caller holds. Its checks run in the order clients rely on (docs/errors.md):
//
//  1. The tenant. A lease belongs to a worker inside a tenant (ADR 0018 rule
//     2), so a task of another tenant is an unknown task, and the answer says
//     nothing about it.
//  2. The deadline of the task.
//  3. The status. The caller compares the worker only after it: a task that
//     nobody holds is domain.ErrTaskNotInProgress for every worker, which
//     tells a worker whose lease was lost that the task moved on.
func (d *DB) inProgressTask(taskID, tenantID string) (*domain.Task, error) {
	taskJSON, err := d.Get(KeyTask(taskID))
	if errors.Is(err, ErrNotFound) {
		return nil, domain.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	var t domain.Task
	if err := sonic.Unmarshal(taskJSON, &t); err != nil {
		return nil, fmt.Errorf("unmarshal task: %w", err)
	}
	if t.TenantID != tenantID {
		return nil, domain.ErrTaskNotFound
	}
	if err := d.checkTaskExpiry(&t); err != nil {
		return nil, err
	}
	if t.Status != domain.StatusInProgress {
		return nil, domain.ErrTaskNotInProgress
	}
	return &t, nil
}

// leasedTask reads the task id, whose stripe the caller holds, for the end of
// its lease. It is nil without an error when there is no lease to end: the task
// is gone, does not decode, is past its deadline or is not in progress.
func (d *DB) leasedTask(id string) (*domain.Task, error) {
	body, err := d.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, decoded := decodeTask(body)
	if !decoded || t.Status != domain.StatusInProgress {
		return nil, nil
	}
	if err := d.checkTaskExpiry(t); err != nil {
		if errors.Is(err, domain.ErrTaskExpired) {
			return nil, nil
		}
		return nil, err
	}
	return t, nil
}

// Progress replaces the progress value of an in-progress task leased to
// workerID. It rewrites only the task body, in one batch on the same
// replicated write path as Heartbeat, and leaves the lease and queue
// indexes untouched. The value is never cleared by later transitions. Like
// Heartbeat it reports whether somebody has asked to cancel the task.
func (r *TaskRepository) Progress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error) {
	t, stripe, err := r.lockHeld(ctx, taskID, workerID, tenantID)
	if err != nil {
		return false, err
	}
	defer stripe.Unlock()

	t.Progress = progress
	t.UpdatedAt = r.now()
	if err := r.db.rewriteTask(t); err != nil {
		return false, err
	}
	return coretask.CancelRequested(t), nil
}

// rewriteTask commits the body of t, whose stripe the caller holds, and nothing
// else: the task stays where it is.
func (d *DB) rewriteTask(t *domain.Task) error {
	body, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}
	b := d.Batch()
	defer b.Close()
	if err := b.Set(KeyTask(t.ID), body, nil); err != nil {
		return err
	}
	return d.CommitBatch(b)
}
