package producer

import (
	"context"
	"maps"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// labelRecorder records the metadata and the trace context of every create it
// is asked to make.
type labelRecorder struct {
	metadata        []map[string]string
	parents, states []string
}

func (r *labelRecorder) CreateTask(ctx context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
	parent, state := tracing.TraceContextStrings(ctx)
	r.metadata, r.parents, r.states = append(r.metadata, coretask.RequestedMetadata(ctx)), append(r.parents, parent), append(r.states, state)
	return &domain.Task{ID: "t"}, nil
}

// TestStreamCreatePassesMetadataAndTraceContext: alone and per item of a batch.
// One item leaves nothing to the next, and a trace_parent that is not valid
// does not cost the task.
func TestStreamCreatePassesMetadataAndTraceContext(t *testing.T) {
	spans.Discard(t)
	rec := &labelRecorder{}
	srv, sess := New(oneByOne{rec}, nil, nil), &streamSession{tenantID: "tenant-a"}
	owner := map[string]string{"owner": "billing"}
	create := func(metadata map[string]string, parent, state string) *producerv1.CreateTask {
		return &producerv1.CreateTask{Command: "render", Payload: []byte(`1`), Metadata: metadata, TraceParent: parent, TraceState: state}
	}
	ctx := context.Background()
	acks := srv.processBatch(ctx, sess, []*producerv1.CreateTask{
		create(owner, spans.TraceParent, spans.TraceState),
		create(nil, "", ""),
		create(nil, "garbage", spans.TraceState),
	})
	acks = append(acks, srv.processCreate(ctx, sess, create(owner, spans.TraceParent, "")))
	for i, ack := range acks {
		if !ack.Ok {
			t.Fatalf("create %d: %+v", i, ack)
		}
	}
	for i, want := range []struct {
		metadata      map[string]string
		parent, state string
	}{
		{owner, spans.TraceParent, spans.TraceState},
		{nil, "", ""},
		{nil, "", ""},
		{owner, spans.TraceParent, ""},
	} {
		if !maps.Equal(rec.metadata[i], want.metadata) || rec.parents[i] != want.parent || rec.states[i] != want.state {
			t.Errorf("create %d passes %v %q %q, want %+v", i, rec.metadata[i], rec.parents[i], rec.states[i], want)
		}
	}
}
