package producer

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0018 rule 3: an idempotency key chosen by a stream client is scoped by
// the tenant of the session, single or batched, exactly as on HTTP.

// keyRecorder records the stored idempotency key and the tenant of every
// create it is asked to make.
type keyRecorder struct{ seen []string }

func (r *keyRecorder) CreateTask(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, idempotencyKey, _, _ string, _ time.Time, _ int, tenantID string) (*domain.Task, error) {
	r.seen = append(r.seen, tenantID+" stores "+idempotencyKey)
	return &domain.Task{ID: "t-" + string(cmd), Command: cmd, TenantID: tenantID}, nil
}

func TestStreamCreateScopesTheIdempotencyKeyByTenant(t *testing.T) {
	rec := &keyRecorder{}
	srv := New(oneByOne{rec}, nil, nil)
	ctx := context.Background()
	create := func(seq uint64, key string) *producerv1.CreateTask {
		return &producerv1.CreateTask{Seq: seq, Command: "render", Payload: []byte(`1`), IdempotencyKey: key}
	}

	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		sess := &streamSession{tenantID: tenant}
		if ack := srv.processCreate(ctx, sess, create(1, "order-42")); !ack.Ok {
			t.Fatalf("%s single: %+v", tenant, ack)
		}
		for _, ack := range srv.processBatch(ctx, sess, []*producerv1.CreateTask{create(2, "order-42"), create(3, "")}) {
			if !ack.Ok {
				t.Fatalf("%s batch: %+v", tenant, ack)
			}
		}
		// NUL would write a component boundary: refused before any create.
		if ack := srv.processCreate(ctx, sess, create(4, tenant+"\x00order-42")); ack.Ok || !proto.Equal(ack.GetRefusal(), refusalOf(errInvalidIdempotency)) {
			t.Fatalf("%s NUL key: %+v", tenant, ack)
		}
	}

	want := []string{
		"tenant-a stores tenant-a\x00order-42", "tenant-a stores tenant-a\x00order-42", "tenant-a stores ",
		"tenant-b stores tenant-b\x00order-42", "tenant-b stores tenant-b\x00order-42", "tenant-b stores ",
	}
	if len(rec.seen) != len(want) {
		t.Fatalf("creates %q, want %q", rec.seen, want)
	}
	for i := range want {
		if rec.seen[i] != want[i] {
			t.Fatalf("create %d: %q, want %q", i, rec.seen[i], want[i])
		}
	}
}
