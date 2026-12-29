package producer

import (
	"context"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// deferralRecorder records the maxDeferrals of every create it is asked to
// make.
type deferralRecorder struct{ seen []int }

func (r *deferralRecorder) CreateTask(ctx context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
	r.seen = append(r.seen, coretask.RequestedMaxDeferrals(ctx))
	return &domain.Task{ID: "t"}, nil
}

// TestStreamCreatePassesMaxDeferrals: alone and per item of a batch; one item
// does not leave its bound to the next.
func TestStreamCreatePassesMaxDeferrals(t *testing.T) {
	rec := &deferralRecorder{}
	srv, sess := New(oneByOne{rec}, nil, nil), &streamSession{tenantID: "tenant-a"}
	create := func(maxDeferrals int32) *producerv1.CreateTask {
		return &producerv1.CreateTask{Command: "render", Payload: []byte(`1`), MaxDeferrals: maxDeferrals}
	}
	ctx := context.Background()
	acks := append(srv.processBatch(ctx, sess, []*producerv1.CreateTask{create(3), create(0)}), srv.processCreate(ctx, sess, create(7)))
	for i, ack := range acks {
		if !ack.Ok {
			t.Fatalf("create %d: %+v", i, ack)
		}
	}
	if len(rec.seen) != 3 || rec.seen[0] != 3 || rec.seen[1] != 0 || rec.seen[2] != 7 {
		t.Fatalf("maxDeferrals seen %v, want [3 0 7]", rec.seen)
	}
}
