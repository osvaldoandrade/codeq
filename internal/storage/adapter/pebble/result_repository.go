package pebble

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"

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

func (r *ResultRepository) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	v, err := r.db.Get(KeyTask(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errors.New("not-found")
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
// pointer in one batch. Returns "not-found" if the task is missing — same
// contract the redis path uses so the sharded wrapper (irrelevant here
// since Pebble is single-instance) can detect orphan submits.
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
			return errors.New("not-found")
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
			return nil, errors.New("not-found")
		}
		return nil, err
	}
	var rec domain.ResultRecord
	if err := sonic.Unmarshal(v, &rec); err != nil {
		return nil, fmt.Errorf("unmarshal result: %w", err)
	}
	return &rec, nil
}

func (r *ResultRepository) GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error) {
	t, terr := r.GetTask(ctx, id)
	if terr != nil {
		return nil, nil, errors.New("task not-found")
	}
	rec, rerr := r.GetResult(ctx, id)
	if rerr != nil {
		return t, nil, errors.New("result not-found")
	}
	return t, rec, nil
}

// UpdateTaskOnComplete atomically finalizes a task: status update, inprog
// removal, lease deletion. All four writes land in one batch so the claim
// path can't observe a half-completed state. Like SaveResult it reads the
// body it rewrites after the leader gate.
func (r *ResultRepository) UpdateTaskOnComplete(ctx context.Context, id string, cmd domain.Command, tenantID string, status domain.TaskStatus, errorMsg string) error {
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	taskJSON, err := r.db.Get(KeyTask(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return errors.New("not-found")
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
	t.Status = status
	t.LastKnownLocation = domain.LocationNone
	t.WorkerID = ""
	t.LeaseUntil = ""
	t.UpdatedAt = r.now()
	if errorMsg != "" {
		t.Error = errorMsg
	}
	updated, _ := sonic.Marshal(&t)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(KeyTask(id), updated, nil); err != nil {
		return err
	}
	if err := b.Delete(KeyInprog(cmd, tenantID, id), nil); err != nil {
		return err
	}
	// Phase 6 / M2: KeyLease eliminated; the in-memory lease is
	// cleared below after the durable commit.
	ttlScore := taskTTLScore(&t, r.now().Add(taskRetention))
	if err := b.Set(KeyTTLIndex(ttlScore, id), nil, nil); err != nil {
		return err
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	r.db.Leases.Delete(id)
	return nil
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
			return fmt.Errorf("task %s not found", u.ID)
		}
		if t.ExpiresAt != nil && u.Status == domain.StatusCompleted {
			// Retired individually after the rest commits (ADR 0012).
			acknowledged = append(acknowledged, t)
			continue
		}
		t.Status = u.Status
		t.LastKnownLocation = domain.LocationNone
		t.WorkerID = ""
		t.LeaseUntil = ""
		t.UpdatedAt = now
		if u.ErrorMsg != "" {
			t.Error = u.ErrorMsg
		}
		updated, _ := sonic.Marshal(t)
		if err := b.Set(KeyTask(u.ID), updated, nil); err != nil {
			return err
		}
		if err := b.Delete(KeyInprog(t.Command, t.TenantID, u.ID), nil); err != nil {
			return err
		}
		// Phase 6 / M2: KeyLease eliminated.
		if err := b.Set(KeyTTLIndex(taskTTLScore(t, now.Add(taskRetention)), u.ID), nil, nil); err != nil {
			return err
		}
	}
	if !b.Empty() {
		if err := r.db.CommitBatch(b); err != nil {
			return err
		}
	}
	for _, u := range updates {
		r.db.Leases.Delete(u.ID)
	}
	for _, t := range acknowledged {
		if err := r.db.retireCompletedAbsolute(t); err != nil {
			return fmt.Errorf("task %s: %w", t.ID, err)
		}
	}
	return nil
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
