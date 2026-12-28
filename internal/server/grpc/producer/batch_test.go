package producer

import (
	"context"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// batchRecorder is a scheduler that remembers the batches it gets. It creates no task
// that comes by itself.
type batchRecorder struct {
	singleCreator
	batches [][]coretask.Create
}

func (r *batchRecorder) CreateTasks(creates []coretask.Create) []coretask.Created {
	r.batches = append(r.batches, creates)
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		if c.Command == "taken" {
			out[i].Err = domain.ErrTaskIDConflict
			continue
		}
		out[i].Task = &domain.Task{ID: "task of " + string(c.Command)}
	}
	return out
}

// The scheduler gets the tasks of one message in one call and in their order, because it
// writes with one commit what comes in one call. What the stream refuses itself is not
// among them, and each ack goes back under the number of its task.
func TestABatchGoesToTheSchedulerAtOnce(t *testing.T) {
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	creator := &batchRecorder{}
	srv := New(creator, nil, nil)
	srv.Limits = limits.Limits{MaxCreateBatch: 10}
	srv.RateLimits = ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 5}, ratelimit.Bucket{}, ratelimit.Bucket{})

	acks := srv.processBatch(context.Background(), &streamSession{tenantID: "acme"}, []*producerv1.CreateTask{
		{Seq: 11, Command: "send mail"},
		nil,
		{Seq: 13, Command: "a"},
		{Seq: 14, Command: "taken"},
		{Seq: 15, Command: "b", DelaySeconds: -1},
		{Seq: 16, Command: "c"},
		{Seq: 17, Command: "beyond-the-rate"},
	})

	if len(creator.batches) != 1 {
		t.Fatalf("the scheduler got %d batches, want one", len(creator.batches))
	}
	commands := make([]string, len(creator.batches[0]))
	for i, c := range creator.batches[0] {
		commands[i] = string(c.Command)
	}
	if want := []string{"a", "taken", "c"}; !slices.Equal(commands, want) {
		t.Errorf("the scheduler got %q, want %q", commands, want)
	}
	type answer struct {
		seq  uint64
		got  string // the task or the code
		done bool
	}
	got := make([]answer, len(acks))
	for i, ack := range acks {
		got[i] = answer{ack.Seq, ack.TaskId + ack.GetRefusal().GetCode(), ack.Ok}
	}
	want := []answer{
		{11, domain.ErrInvalidCommand.Code, false},
		{0, errNilRequest.Code, false},
		{13, "task of a", true},
		{14, domain.ErrTaskIDConflict.Code, false},
		{15, errInvalidDelay.Code, false},
		{16, "task of c", true},
		{17, domain.ErrRateLimited.Code, false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("the acks are %+v, want %+v", got, want)
	}
}
