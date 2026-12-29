package producer

import (
	"context"
	"slices"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type concurrency struct {
	key   string
	limit int
}

// concurrencyRecorder records the concurrency fields of every create it is asked to
// make.
type concurrencyRecorder struct{ seen []concurrency }

func (r *concurrencyRecorder) CreateTask(ctx context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
	key, limit := coretask.RequestedConcurrency(ctx)
	r.seen = append(r.seen, concurrency{key, limit})
	return &domain.Task{ID: "t"}, nil
}

func keyedTask(key string, limit int32) *producerv1.CreateTask {
	return &producerv1.CreateTask{Command: "render", Payload: []byte(`1`), ConcurrencyKey: key, ConcurrencyLimit: limit}
}

// TestStreamCreatePassesTheConcurrencyKey: alone and per item of a batch, in the
// order of the batch; one item leaves nothing to the next.
func TestStreamCreatePassesTheConcurrencyKey(t *testing.T) {
	rec := &concurrencyRecorder{}
	srv, sess := New(oneByOne{rec}, nil, nil), &streamSession{tenantID: "tenant-a"}
	ctx := context.Background()
	acks := srv.processBatch(ctx, sess, []*producerv1.CreateTask{keyedTask("b", 2), keyedTask("", 0), keyedTask("a", 0), keyedTask("b", 3)})
	acks = append(acks, srv.processCreate(ctx, sess, keyedTask("alone", 10000)))
	for i, ack := range acks {
		if !ack.Ok {
			t.Fatalf("create %d: %+v", i, ack)
		}
	}
	if want := []concurrency{{"b", 2}, {}, {"a", 0}, {"b", 3}, {"alone", 10000}}; !slices.Equal(rec.seen, want) {
		t.Fatalf("the creates pass %v, want %v", rec.seen, want)
	}
}

// TestKeyedStreamCreatesDrawOnTheRate: tasks of one key are no single create for the
// rate of the tenant. Each takes a token, and the ones beyond the rate are refused.
func TestKeyedStreamCreatesDrawOnTheRate(t *testing.T) {
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	rec := &concurrencyRecorder{}
	srv, sess := New(oneByOne{rec}, nil, nil), &streamSession{tenantID: "tenant-a"}
	srv.RateLimits = ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 3}, ratelimit.Bucket{}, ratelimit.Bucket{})
	ctx := context.Background()
	acks := srv.processBatch(ctx, sess, []*producerv1.CreateTask{keyedTask("a", 1), keyedTask("a", 2)})
	acks = append(acks, srv.processCreate(ctx, sess, keyedTask("a", 3)))
	acks = append(acks, srv.processBatch(ctx, sess, []*producerv1.CreateTask{keyedTask("a", 4), keyedTask("a", 5)})...)
	acks = append(acks, srv.processCreate(ctx, sess, keyedTask("a", 6)))
	limited := domain.ErrRateLimited.Code
	for i, want := range []string{"", "", "", limited, limited, limited} {
		if acks[i].GetRefusal().GetCode() != want || acks[i].Ok != (want == "") {
			t.Fatalf("create %d: %+v, want the code %q", i, acks[i], want)
		}
	}
	if want := []concurrency{{"a", 1}, {"a", 2}, {"a", 3}}; !slices.Equal(rec.seen, want) {
		t.Fatalf("created %v, want %v", rec.seen, want)
	}
}
