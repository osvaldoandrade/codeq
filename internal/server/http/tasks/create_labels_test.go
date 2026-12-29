package tasks

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keyMetadata    = "metadata"
	keyTraceParent = "traceParent"
	keyTraceState  = "traceState"

	otherTraceParent = "00-11111111111111111111111111111111-2222222222222222-00"
)

// createdLabels is what a create hands to the scheduler next to its arguments:
// the metadata and the trace context that is active.
type createdLabels struct {
	metadata      map[string]string
	parent, state string
}

func labelRecorder(seen *[]createdLabels) *mockSchedulerService {
	return &mockSchedulerService{createFunc: func(ctx context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
		parent, state := tracing.TraceContextStrings(ctx)
		*seen = append(*seen, createdLabels{coretask.RequestedMetadata(ctx), parent, state})
		return &domain.Task{ID: "t", Command: cmd, Metadata: coretask.RequestedMetadata(ctx)}, nil
	}}
}

func labeledItem(fields map[string]any) map[string]any {
	item := map[string]any{keyCommand: "GENERATE_MASTER", keyPayload: 1}
	maps.Copy(item, fields)
	return item
}

// TestCreatePassesMetadataAndTraceContext holds the single and the batch create
// to one rule: the trace context an item names wins over the one of the
// request, and an item without a valid one belongs to the request. One item of
// a batch leaves nothing to the next.
func TestCreatePassesMetadataAndTraceContext(t *testing.T) {
	spans.Discard(t)
	items := []map[string]any{
		labeledItem(map[string]any{keyMetadata: map[string]string{"owner": "billing"}, keyTraceParent: otherTraceParent, keyTraceState: "a=b"}),
		labeledItem(nil),
		labeledItem(map[string]any{keyMetadata: map[string]string{}, keyTraceParent: "garbage", keyTraceState: "a=b"}),
		labeledItem(map[string]any{keyTraceParent: otherTraceParent}),
		labeledItem(map[string]any{keyTraceState: "a=b"}),
	}
	want := []createdLabels{
		{map[string]string{"owner": "billing"}, otherTraceParent, "a=b"},
		{nil, spans.TraceParent, spans.TraceState},
		{nil, spans.TraceParent, spans.TraceState},
		{nil, otherTraceParent, ""},
		{nil, spans.TraceParent, spans.TraceState},
	}
	expect := func(got []createdLabels, how string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d creates, want %d", how, len(got), len(want))
		}
		for i := range want {
			if !maps.Equal(got[i].metadata, want[i].metadata) || got[i].parent != want[i].parent || got[i].state != want[i].state {
				t.Errorf("%s: create %d passes %+v, want %+v", how, i, got[i], want[i])
			}
		}
	}
	request := tracing.ContextWithRemoteParent(context.Background(), spans.TraceParent, spans.TraceState)

	var single []createdLabels
	for _, item := range items {
		ctx, rec := newTestContext(t, jsonBody(t, item))
		ctx.Request = ctx.Request.WithContext(request)
		NewCreateTaskController(labelRecorder(&single)).Handle(ctx)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
	expect(single, "single")

	var batch []createdLabels
	ctx, rec := newTestContext(t, jsonBody(t, map[string]any{keyTasks: items}))
	ctx.Request = ctx.Request.WithContext(request)
	NewBatchCreateTaskController(labelRecorder(&batch), testLimits).Handle(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	expect(batch, "batch")
	var answer struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || len(answer.Results) != len(items) || answer.Results[0].Task.Metadata["owner"] != "billing" {
		t.Fatalf("batch answer %s (%v); want the metadata of the first task", rec.Body.String(), err)
	}
}

func TestCreateRefusesMetadataThatIsNotText(t *testing.T) {
	for name, metadata := range map[string]any{
		"a number": map[string]any{"attempt": 1},
		"an array": []string{"owner"},
		"nested":   map[string]any{"owner": map[string]string{"team": "billing"}},
		"a string": "owner=billing",
	} {
		var seen []createdLabels
		ctx, rec := newTestContext(t, jsonBody(t, labeledItem(map[string]any{keyMetadata: metadata})))
		NewCreateTaskController(labelRecorder(&seen)).Handle(ctx)
		expectCode(t, name, rec, domain.ErrInvalidRequest)
		if len(seen) != 0 {
			t.Errorf("%s: the task was created", name)
		}
	}
}
