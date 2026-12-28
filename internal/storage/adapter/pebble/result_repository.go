package pebble

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ResultRepository backs *ResultRepository against the same Pebble DB
// that holds the task data. Atomicity for compound operations (finalize +
// inprog cleanup + lease delete + result write) comes from pebble.Batch.
type ResultRepository struct {
	db *DB
	tz *time.Location
	// clock, when set, replaces time.Now for now(). Tests use it; production
	// leaves it nil.
	clock func() time.Time
}

// NewResultRepository creates a ResultRepository on top of an open DB.
func NewResultRepository(db *DB, tz *time.Location) *ResultRepository {
	return &ResultRepository{db: db, tz: tz}
}

func (r *ResultRepository) now() time.Time {
	if r.clock != nil {
		return r.clock().In(r.tz)
	}
	return time.Now().In(r.tz)
}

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

// recordJSON decodes a stored result and leaves its numbers as the worker wrote
// them. A float64 would change the last digits of a whole number above 2^53.
var recordJSON = sonic.Config{UseNumber: true}.Froze()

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
	if err := recordJSON.Unmarshal(v, &rec); err != nil {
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

// storedResult is the ResultKey of a task that has a result. It tells no more
// than that; the result is stored under the ID of the task.
const storedResult = "codeq:results"

// Finish ends a task with the result of the worker that holds it, in one
// commit.
func (r *ResultRepository) Finish(ctx context.Context, submission coretask.Submission) (*domain.Task, error) {
	out := r.FinishMany(ctx, []coretask.Submission{submission})
	return out[0].Task, out[0].Err
}

// FinishMany ends several tasks, each with the result of the worker that holds
// it. Those that end like any other task share one commit. A task with an
// absolute deadline that was acknowledged (ADR 0012) or cancelled leaves nothing
// to retain and retires in a commit of its own.
func (r *ResultRepository) FinishMany(ctx context.Context, submissions []coretask.Submission) []coretask.Finished {
	out := make([]coretask.Finished, len(submissions))
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		for i := range out {
			out[i].Err = err
		}
		return out
	}
	ids := make([]string, len(submissions))
	for i, s := range submissions {
		ids[i] = s.Result.TaskID
	}
	stripes := r.db.lockTasks(ids)
	defer stripes.Unlock()
	taken := make(map[string]struct{}, len(submissions))
	together := make([]int, 0, len(submissions))
	for i, s := range submissions {
		task, err := r.submittable(s, taken)
		switch {
		case err != nil:
		case task.ExpiresAt != nil && s.Result.Status != domain.StatusFailed:
			err = r.db.retireCompletedAbsolute(ctx, task)
		default:
			together = append(together, i)
		}
		if err != nil {
			task = nil
		}
		out[i] = coretask.Finished{Task: task, Err: err}
	}
	r.finishTogether(submissions, together, out)
	for i, s := range submissions {
		if out[i].Err == nil && s.Result.Status == domain.StatusCancelled {
			metrics.TaskCancelledTotal.WithLabelValues(metrics.Command(out[i].Task.Command), coretask.PhaseInProgress).Inc()
		}
	}
	return out
}

// submittable reads the task s finishes, whose stripe the caller holds, and
// refuses a submission that may not. taken holds the tasks earlier submissions
// of the same call finish.
func (r *ResultRepository) submittable(s coretask.Submission, taken map[string]struct{}) (*domain.Task, error) {
	id := s.Result.TaskID
	task, err := r.db.inProgressTask(id, s.TenantID)
	if err != nil {
		return nil, err
	}
	if err := coretask.SubmitterMay(task, s.WorkerID); err != nil {
		return nil, err
	}
	if err := coretask.OutcomeMay(task, s.Result.Status); err != nil {
		return nil, err
	}
	if _, again := taken[id]; again {
		return nil, domain.ErrTaskNotInProgress
	}
	taken[id] = struct{}{}
	return task, nil
}

// finishTogether ends the tasks at the given positions of out in one commit. A
// failure is the answer to each of them, because none was written. A deadline
// that passes before the commit keeps only its own task back.
func (r *ResultRepository) finishTogether(submissions []coretask.Submission, positions []int, out []coretask.Finished) {
	err := r.commitCompletions(submissions, positions, out)
	for errors.Is(err, domain.ErrTaskExpired) {
		live := make([]int, 0, len(positions))
		for _, i := range positions {
			if expired := r.db.checkTaskExpiry(out[i].Task); expired != nil {
				out[i] = coretask.Finished{Err: expired}
				continue
			}
			live = append(live, i)
		}
		if len(live) == len(positions) {
			break
		}
		positions = live
		err = r.commitCompletions(submissions, positions, out)
	}
	for _, i := range positions {
		if err != nil {
			out[i] = coretask.Finished{Err: err}
			continue
		}
		r.db.Leases.Delete(out[i].Task.ID)
	}
}

// commitCompletions writes the end of the tasks at the given positions of out.
// The tasks in out stay as they were read until the commit has succeeded, so a
// refused one can be tried again from there.
func (r *ResultRepository) commitCompletions(submissions []coretask.Submission, positions []int, out []coretask.Finished) error {
	if len(positions) == 0 {
		return nil
	}
	now := r.now()
	b := r.db.Batch()
	defer b.Close()
	ended := make([]domain.Task, len(positions))
	routes := make([]deadLetterRoute, len(positions))
	for n, i := range positions {
		ended[n] = *out[i].Task
		var err error
		if routes[n], err = r.db.stageCompletion(b, &ended[n], submissions[i].Result, "", now); err != nil {
			return err
		}
	}
	if err := r.db.CommitBatch(b); err != nil {
		return err
	}
	for n, i := range positions {
		out[i].Task = &ended[n]
		r.db.announceRoute(routes[n])
	}
	return nil
}

// stageCompletion adds to b the end of t with result, which its worker
// submitted or which says that the task was cancelled, and starts its
// retention. The attempt log has the delivery with why as its error, or with the
// error of the result if why is empty. The lease is in memory; the caller drops
// it once b is committed. It returns what stageFinish does.
func (d *DB) stageCompletion(b *pebbledb.Batch, t *domain.Task, result domain.ResultRecord, why string, now time.Time) (deadLetterRoute, error) {
	result = coretask.SettledResult(t, result)
	record, err := sonic.Marshal(result)
	if err != nil {
		return deadLetterRoute{}, fmt.Errorf("marshal result: %w", err)
	}
	ended := coretask.EndAttempt(t, coretask.OutcomeOf(result.Status), cmp.Or(why, result.Error))
	t.ResultKey = storedResult
	if err := errors.Join(b.Set(KeyResult(t.ID), record, nil), d.stageTimeEntry(b, t, now)); err != nil {
		return deadLetterRoute{}, err
	}
	return d.stageFinish(b, t, result.Status, result.Error, ended, now)
}

// DecodeBase64 decodes the content of an artifact, with or without the padding
// at its end.
func (r *ResultRepository) DecodeBase64(str string) ([]byte, error) {
	if m := len(str) % 4; m != 0 {
		str += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(str)
}
