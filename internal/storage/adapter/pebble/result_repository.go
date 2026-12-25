package pebble

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ResultRepository backs *ResultRepository against the same Pebble DB
// that holds the task data. Atomicity for compound operations (finalize +
// inprog cleanup + lease delete + result write) comes from pebble.Batch.
type ResultRepository struct {
	db *DB
	tz *time.Location
}

// NewResultRepository creates a ResultRepository on top of an open DB.
func NewResultRepository(db *DB, tz *time.Location) *ResultRepository {
	return &ResultRepository{db: db, tz: tz}
}

func (r *ResultRepository) now() time.Time { return time.Now().In(r.tz) }

// GetTask returns the stored task, or domain.ErrTaskNotFound. A task past its
// deadline is domain.ErrTaskExpired.
func (r *ResultRepository) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	v, err := r.db.Get(KeyTask(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, domain.ErrTaskNotFound
		}
		return nil, err
	}
	var t domain.Task
	if err := sonic.Unmarshal(v, &t); err != nil {
		return nil, fmt.Errorf("unmarshal task: %w", err)
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		return nil, err
	}
	return &t, nil
}

// SaveResult writes the result record and updates the task's ResultKey
// pointer in one batch. Returns domain.ErrTaskNotFound if the task is missing.
//
// It writes back the body it reads, so on Raft the read comes after the
// leader gate: a body older than the log would undo what the previous leader
// committed.
func (r *ResultRepository) SaveResult(ctx context.Context, rec domain.ResultRecord, _ domain.Command, _ string) error {
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	taskJSON, err := r.db.Get(KeyTask(rec.TaskID))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return domain.ErrTaskNotFound
		}
		return err
	}
	var t domain.Task
	if err := sonic.Unmarshal(taskJSON, &t); err != nil {
		return fmt.Errorf("unmarshal task: %w", err)
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		return err
	}
	t.ResultKey = "codeq:results" // mirrors the Redis sentinel for API compat
	taskUpdated, _ := sonic.Marshal(&t)
	resJSON, _ := sonic.Marshal(rec)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(KeyResult(rec.TaskID), resJSON, nil); err != nil {
		return err
	}
	if err := b.Set(KeyTask(rec.TaskID), taskUpdated, nil); err != nil {
		return err
	}
	ttlScore := taskTTLScore(&t, r.now().Add(taskRetention))
	if err := b.Set(KeyTTLIndex(ttlScore, rec.TaskID), nil, nil); err != nil {
		return err
	}
	return r.db.CommitBatch(b)
}

// errNoResult answers a read of a result that was never submitted.
var errNoResult = domain.ErrNotFound.Withf("this task has no result yet")

// GetResult returns the stored result, or an error with the code of
// domain.ErrNotFound.
func (r *ResultRepository) GetResult(ctx context.Context, id string) (*domain.ResultRecord, error) {
	// Legacy orphan-result behavior is preserved. Absolute results are visible
	// only while their accepted task remains live.
	if identity, err := r.db.readAbsoluteIdentity(id); err != nil {
		return nil, err
	} else if identity != nil {
		if _, err := r.GetTask(ctx, id); err != nil {
			return nil, err
		}
	}
	v, err := r.db.Get(KeyResult(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errNoResult
		}
		return nil, err
	}
	var rec domain.ResultRecord
	if err := sonic.Unmarshal(v, &rec); err != nil {
		return nil, fmt.Errorf("unmarshal result: %w", err)
	}
	return &rec, nil
}

// GetTaskAndResult returns the task and its result. The error says which of
// the two is missing, and the task comes back even when it has no result.
func (r *ResultRepository) GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error) {
	t, err := r.GetTask(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	rec, err := r.GetResult(ctx, id)
	if err != nil {
		return t, nil, err
	}
	return t, rec, nil
}

// UpdateTaskOnComplete atomically finalizes a task: status update, inprog
// removal, dead-letter entry of a FAILED one. The writes land in one batch so
// the claim path can't observe a half-completed state. Like SaveResult it reads
// the body it rewrites after the leader gate.
func (r *ResultRepository) UpdateTaskOnComplete(ctx context.Context, id string, _ domain.Command, _ string, status domain.TaskStatus, errorMsg string) error {
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	taskJSON, err := r.db.Get(KeyTask(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return domain.ErrTaskNotFound
		}
		return err
	}
	var t domain.Task
	if err := sonic.Unmarshal(taskJSON, &t); err != nil {
		return fmt.Errorf("unmarshal task: %w", err)
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		return err
	}
	if t.ExpiresAt != nil && status == domain.StatusCompleted {
		// An acknowledged absolute task leaves nothing to retain (ADR 0012).
		return r.db.retireCompletedAbsolute(&t)
	}
	b := r.db.Batch()
	defer b.Close()
	if err := stageCompletion(b, &t, status, errorMsg, r.now()); err != nil {
		return err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	r.db.Leases.Delete(id)
	return nil
}

// stageCompletion adds to b the end of t, which is in progress, with the
// result its worker submitted, and starts its retention. A FAILED one goes to
// the dead-letter queue like every other failed task. The lease is in memory;
// the caller drops it once b is committed.
func stageCompletion(b *pebbledb.Batch, t *domain.Task, status domain.TaskStatus, errorMsg string, now time.Time) error {
	retention := b.Set(KeyTTLIndex(taskTTLScore(t, now.Add(taskRetention)), t.ID), nil, nil)
	if status == domain.StatusFailed {
		return errors.Join(retention, stageDeadLetter(b, t, errorMsg, now))
	}
	t.Status, t.LastKnownLocation, t.Error = status, domain.LocationNone, errorMsg
	t.WorkerID, t.LeaseUntil, t.UpdatedAt = "", "", now
	body, err := sonic.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal task: %w", err)
	}
	return errors.Join(
		retention,
		b.Set(KeyTask(t.ID), body, nil),
		b.Delete(KeyInprog(t.Command, t.TenantID, t.ID), nil),
	)
}

func (r *ResultRepository) RemoveFromInprogAndClearLease(ctx context.Context, id string, cmd domain.Command, tenantID string) error {
	b := r.db.Batch()
	defer b.Close()
	if err := b.Delete(KeyInprog(cmd, tenantID, id), nil); err != nil {
		return err
	}
	// Phase 6 / M2: KeyLease eliminated.
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	r.db.Leases.Delete(id)
	return nil
}

// DecodeBase64 mirrors the redis-side helper used by the result service
// when sniffing artifact bodies.
func (r *ResultRepository) DecodeBase64(str string) ([]byte, error) {
	if m := len(str) % 4; m != 0 {
		str += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(str)
}

func (r *ResultRepository) GetTasksBatch(ctx context.Context, ids []string) (map[string]*domain.Task, error) {
	out := make(map[string]*domain.Task, len(ids))
	for _, id := range ids {
		v, err := r.db.Get(KeyTask(id))
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("get %s: %w", id, err)
		}
		var t domain.Task
		if err := sonic.Unmarshal(v, &t); err != nil {
			return nil, fmt.Errorf("unmarshal %s: %w", id, err)
		}
		if err := r.db.checkTaskExpiry(&t); err != nil {
			if errors.Is(err, domain.ErrTaskExpired) {
				continue
			}
			return nil, err
		}
		out[id] = &t
	}
	return out, nil
}

// BatchUpdateTasksOnComplete finalizes every update in a single batch.
// Mirrors the redis TxPipeline semantics: all-or-nothing. The bodies it
// rewrites are read after the leader gate.
func (r *ResultRepository) BatchUpdateTasksOnComplete(ctx context.Context, updates []domain.TaskCompleteUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	ids := make([]string, len(updates))
	for i, u := range updates {
		ids[i] = u.ID
	}
	tasks, err := r.GetTasksBatch(ctx, ids)
	if err != nil {
		return fmt.Errorf("batch fetch tasks: %w", err)
	}

	now := r.now()
	b := r.db.Batch()
	defer b.Close()
	var acknowledged []*domain.Task
	for _, u := range updates {
		t, ok := tasks[u.ID]
		if !ok {
			return fmt.Errorf("task %s: %w", u.ID, domain.ErrTaskNotFound)
		}
		if t.ExpiresAt != nil && u.Status == domain.StatusCompleted {
			// Retired individually after the rest commits (ADR 0012).
			acknowledged = append(acknowledged, t)
			continue
		}
		if err := stageCompletion(b, t, u.Status, u.ErrorMsg, now); err != nil {
			return err
		}
	}
	committed := 0
	if !b.Empty() {
		if err := r.db.CommitBatch(b); err != nil {
			return err
		}
		committed++
	}
	for _, u := range updates {
		r.db.Leases.Delete(u.ID)
	}
	for _, t := range acknowledged {
		if err := r.db.retireCompletedAbsolute(t); err != nil {
			return partlyApplied(committed, fmt.Errorf("task %s: %w", t.ID, err))
		}
		committed++
	}
	return nil
}

// partlyApplied returns the error of a call that writes in several commits
// and failed after the given number of them. The one error stands for every
// item of the call, and some of the items are written, so its code is
// domain.ErrOutcomeUnknown whatever the code of err says about the last one.
func partlyApplied(commits int, err error) error {
	if commits == 0 {
		return err
	}
	return fmt.Errorf("after %d commits: %w: %w", commits, err, domain.ErrOutcomeUnknown)
}

func (r *ResultRepository) BatchRemoveFromInprogAndClearLease(ctx context.Context, deletes []domain.TaskDeleteInfo) error {
	if len(deletes) == 0 {
		return nil
	}
	b := r.db.Batch()
	defer b.Close()
	for _, d := range deletes {
		if err := b.Delete(KeyInprog(d.Command, d.TenantID, d.ID), nil); err != nil {
			return err
		}
		// Phase 6 / M2: KeyLease eliminated.
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	for _, d := range deletes {
		r.db.Leases.Delete(d.ID)
	}
	return nil
}
