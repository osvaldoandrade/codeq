package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Heartbeat extends the lease workerID holds on a task of tenantID.
func (r *TaskRepository) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) error {
	t, err := r.heldTask(ctx, taskID, workerID, tenantID)
	if err != nil {
		return err
	}

	now := r.now()
	until := now.Add(time.Duration(extendSeconds) * time.Second).UTC()
	until, err = r.db.limitTaskLease(t, until)
	if err != nil {
		return err
	}
	t.LeaseUntil = taskLeaseText(t, until)
	t.UpdatedAt = now
	t.LastKnownLocation = domain.LocationInProgress
	updated, _ := sonic.Marshal(t)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return err
	}
	// Phase 6 / M2: KeyLease eliminated; lease lives in memory.
	ttlScore := taskTTLScore(t, now.Add(taskRetention))
	if err := b.Set(KeyTTLIndex(ttlScore, taskID), nil, nil); err != nil {
		return err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	// Extend in memory only if we still own the lease — Extend
	// returns false if reaper requeued the task between Get and now.
	// We tolerate that and let the caller see no error (matches the
	// pre-M2 behavior where Heartbeat blind-set the lease key).
	r.leases.Extend(taskID, workerID, tenantID, taskLeaseUnix(t, until))
	return nil
}

// heldTask is the start of every lease-holder operation. It passes the leader
// gate, reads the task and compares its worker last: only workerID of tenantID
// gets the task.
func (r *TaskRepository) heldTask(ctx context.Context, taskID, workerID, tenantID string) (*domain.Task, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	t, err := r.inProgressTask(taskID, tenantID)
	if err != nil {
		return nil, err
	}
	if t.WorkerID != workerID {
		return nil, domain.ErrNotLeaseOwner
	}
	return t, nil
}

// inProgressTask reads the task of a lease-holder operation. Its checks run
// in the order clients rely on (docs/errors.md):
//
//  1. The tenant. A lease belongs to a worker inside a tenant (ADR 0018 rule
//     2), so a task of another tenant is an unknown task, and the answer says
//     nothing about it.
//  2. The deadline of the task.
//  3. The status. The caller compares the worker only after it: a task that
//     nobody holds is domain.ErrTaskNotInProgress for every worker, which
//     tells a worker whose lease was lost that the task moved on.
func (r *TaskRepository) inProgressTask(taskID, tenantID string) (*domain.Task, error) {
	taskJSON, err := r.db.Get(KeyTask(taskID))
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
	if err := r.db.checkTaskExpiry(&t); err != nil {
		return nil, err
	}
	if t.Status != domain.StatusInProgress {
		return nil, domain.ErrTaskNotInProgress
	}
	return &t, nil
}

// Progress replaces the progress value of an in-progress task leased to
// workerID. It rewrites only the task body, in one batch on the same
// replicated write path as Heartbeat, and leaves the lease and queue
// indexes untouched. The value is never cleared by later transitions.
func (r *TaskRepository) Progress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) error {
	t, err := r.heldTask(ctx, taskID, workerID, tenantID)
	if err != nil {
		return err
	}

	t.Progress = progress
	t.UpdatedAt = r.now()
	updated, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return err
	}
	return r.db.CommitBatch(b)
}
