package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Heartbeat extends the lease workerID holds on a task of tenantID.
func (r *TaskRepository) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) error {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	t, err := r.inProgressTask(taskID, tenantID)
	if err != nil {
		return err
	}
	if t.WorkerID != workerID {
		return domain.ErrNotLeaseOwner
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
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	t, err := r.inProgressTask(taskID, tenantID)
	if err != nil {
		return err
	}
	if t.WorkerID != workerID {
		return domain.ErrNotLeaseOwner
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

// Abandon gives a task of tenantID back to the ready queue. An empty workerID
// skips the worker comparison; the tenant is always compared.
func (r *TaskRepository) Abandon(ctx context.Context, taskID, workerID, tenantID string) error {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	t, err := r.inProgressTask(taskID, tenantID)
	if err != nil {
		return err
	}
	if workerID != "" && t.WorkerID != workerID {
		return domain.ErrNotLeaseOwner
	}

	now := r.now()
	t.Status = domain.StatusPending
	t.LastKnownLocation = domain.LocationPending
	t.WorkerID = ""
	t.LeaseUntil = ""
	t.UpdatedAt = now
	updated, _ := sonic.Marshal(t)
	prio := coretask.NormalizePriority(t.Priority)
	seq := r.db.NextSeq()

	b := r.db.Batch()
	defer b.Close()
	if err := b.Delete(KeyInprog(t.Command, t.TenantID, taskID), nil); err != nil {
		return err
	}
	// Phase 6 / M2: no KeyLease delete needed; in-memory drop below.
	if err := b.Set(KeyPending(t.Command, t.TenantID, prio, seq, taskID), nil, nil); err != nil {
		return err
	}
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	r.leases.Delete(taskID)
	r.publishPending(t.Command, t.TenantID, prio, seq, taskID)
	return nil
}

// Nack counts a failed attempt of a task of tenantID and requeues it, delayed
// by delaySeconds, or dead-letters it once its attempts ran out. An empty
// workerID skips the worker comparison (lease repair names the task's own
// tenant); the tenant is always compared.
func (r *TaskRepository) Nack(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, maxAttemptsDefault int, reason string) (int, bool, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return 0, false, err
	}
	t, err := r.inProgressTask(taskID, tenantID)
	if err != nil {
		return 0, false, err
	}
	if workerID != "" && t.WorkerID != workerID {
		return 0, false, domain.ErrNotLeaseOwner
	}
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = maxAttemptsDefault
	}
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = 1
	}
	t.Attempts++

	now := r.now()
	if t.Attempts >= t.MaxAttempts {
		if reason == "" {
			reason = "MAX_ATTEMPTS"
		}
		t.Status = domain.StatusFailed
		t.LastKnownLocation = domain.LocationDLQ
		t.WorkerID = ""
		t.LeaseUntil = ""
		t.Error = reason
		t.UpdatedAt = now
		updated, _ := sonic.Marshal(t)

		b := r.db.Batch()
		defer b.Close()
		if err := b.Delete(KeyInprog(t.Command, t.TenantID, taskID), nil); err != nil {
			return 0, false, err
		}
		// Phase 6 / M2: KeyLease eliminated.
		if err := b.Set(KeyDLQ(t.Command, t.TenantID, taskID), nil, nil); err != nil {
			return 0, false, err
		}
		if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
			return 0, false, err
		}
		if err := r.db.CommitBatch(b); err != nil {
			return 0, false, err
		}
		r.leases.Delete(taskID)
		metrics.TaskCompletedTotal.WithLabelValues(string(t.Command), string(t.Status)).Inc()
		if d := now.Sub(t.CreatedAt).Seconds(); d >= 0 {
			metrics.TaskProcessingLatencySeconds.WithLabelValues(string(t.Command), string(t.Status)).Observe(d)
		}
		return 0, true, nil
	}

	if delaySeconds <= 0 {
		return r.requeueNow(t, taskID)
	}

	visibleAt := now.Add(time.Duration(delaySeconds) * time.Second).UTC()
	t.Status = domain.StatusPending
	t.LastKnownLocation = domain.LocationDelayed
	t.WorkerID = ""
	t.LeaseUntil = ""
	t.Error = ""
	t.UpdatedAt = now
	updated, _ := sonic.Marshal(t)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Delete(KeyInprog(t.Command, t.TenantID, taskID), nil); err != nil {
		return 0, false, err
	}
	// Phase 6 / M2: KeyLease eliminated.
	score := unixSeconds(visibleAt)
	if err := b.Set(KeyDelayed(t.Command, t.TenantID, score, taskID), nil, nil); err != nil {
		return 0, false, err
	}
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return 0, false, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return 0, false, err
	}
	r.leases.Delete(taskID)
	r.NoteDelayed(t.Command, t.TenantID)
	return delaySeconds, false, nil
}

// requeueNow puts a nacked task back on the ready queue. delaySeconds 0
// is the proto contract: the task is claimable as soon as this commit lands.
func (r *TaskRepository) requeueNow(t *domain.Task, taskID string) (int, bool, error) {
	now := r.now()
	t.Status = domain.StatusPending
	t.LastKnownLocation = domain.LocationPending
	t.WorkerID = ""
	t.LeaseUntil = ""
	t.Error = ""
	t.UpdatedAt = now
	updated, _ := sonic.Marshal(t)
	prio := coretask.NormalizePriority(t.Priority)
	seq := r.db.NextSeq()

	b := r.db.Batch()
	defer b.Close()
	if err := b.Delete(KeyInprog(t.Command, t.TenantID, taskID), nil); err != nil {
		return 0, false, err
	}
	if err := b.Set(KeyPending(t.Command, t.TenantID, prio, seq, taskID), nil, nil); err != nil {
		return 0, false, err
	}
	if err := b.Set(KeyTask(taskID), updated, nil); err != nil {
		return 0, false, err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return 0, false, err
	}
	r.leases.Delete(taskID)
	r.publishPending(t.Command, t.TenantID, prio, seq, taskID)
	return 0, false, nil
}
