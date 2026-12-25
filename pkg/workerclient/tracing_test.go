package workerclient

import (
	"context"
	"maps"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// handled runs a handler that returns res on t and gives back the span context
// the handler saw.
func handled(ctx context.Context, t Task, res Result) trace.SpanContext {
	var seen trace.SpanContext
	s := &session{tracer: otel.Tracer(tracerName)}
	s.handle(ctx, func(ctx context.Context, _ Task) Result {
		seen = trace.SpanContextFromContext(ctx)
		return res
	}, t)
	return seen
}

// TestHandlerRunsInASpanOfItsTask: with a tracer provider set, the span of a
// handler is a child of the span that created the task, names the task, and
// says whether the run failed.
func TestHandlerRunsInASpanOfItsTask(t *testing.T) {
	recorded := spans.Record(t)
	task := Task{ID: "t-1", Command: "render", TenantID: "tenant-a", Attempts: 2, TraceParent: spans.TraceParent, TraceState: spans.TraceState}
	// The program that runs the client is in a trace of its own.
	ctx, program := otel.Tracer("test").Start(context.Background(), "program")
	defer program.End()

	for name, tc := range map[string]struct {
		result Result
		status codes.Code
		text   string
	}{
		"completed":               {Completed(nil), codes.Unset, ""},
		"failed":                  {Failed("no such order"), codes.Error, "no such order"},
		"nacked":                  {Nack(5, "busy"), codes.Error, "busy"},
		"given back":              {Defer(5, "no room"), codes.Unset, ""},
		"abandoned":               {Abandon(), codes.Unset, ""},
		"cancelled":               {Cancelled(), codes.Unset, ""},
		"nacked without a reason": {NackWithBackoff(""), codes.Error, ""},
	} {
		recorded.Reset()
		seen := handled(ctx, task, tc.result)
		all := spans.InTrace(recorded, spans.TraceID)
		if len(all) != 1 {
			t.Fatalf("%s: in the trace of the task %+v, want one span", name, all)
		}
		span := all[0]
		if span.Name != "codeq.task.handle" || span.SpanKind != trace.SpanKindConsumer || spans.Parent(span.Parent) != spans.TraceParent {
			t.Fatalf("%s: %s span %q below %q; want a consumer span below the one that created the task", name, span.SpanKind, span.Name, spans.Parent(span.Parent))
		}
		if !seen.Equal(span.SpanContext) || seen.TraceState().String() != spans.TraceState {
			t.Fatalf("%s: the handler saw %v, want its own span %v", name, seen, span.SpanContext)
		}
		if span.Status.Code != tc.status || span.Status.Description != tc.text {
			t.Errorf("%s: status %v, want %v %q", name, span.Status, tc.status, tc.text)
		}
		want := map[attribute.Key]string{"codeq.task_id": "t-1", "codeq.command": "render", "codeq.tenant_id": "tenant-a", "codeq.attempts": "2"}
		got := map[attribute.Key]string{}
		for _, attr := range span.Attributes {
			got[attr.Key] = attr.Value.String()
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: attributes %v, want %v", name, got, want)
		}
	}

	// A task without a trace, or with one that cannot be read, leaves the
	// handler in the trace of the program.
	for _, parent := range []string{"", "garbage"} {
		if seen := handled(ctx, Task{ID: "t-2", TraceParent: parent}, Completed(nil)); seen.TraceID() != program.SpanContext().TraceID() {
			t.Errorf("traceParent %q: the handler is in trace %s, want the one of the program", parent, seen.TraceID())
		}
	}
}

// TestHandlerGetsTheTraceWithoutAProvider: nothing is recorded, and what the
// handler calls still carries the trace of the task, as it was created.
func TestHandlerGetsTheTraceWithoutAProvider(t *testing.T) {
	spans.Discard(t)
	seen := handled(context.Background(), Task{TraceParent: spans.TraceParent, TraceState: spans.TraceState}, Completed(nil))
	if spans.Parent(seen) != spans.TraceParent || seen.TraceState().String() != spans.TraceState {
		t.Fatalf("the handler saw %q %q, want the trace context of the task", spans.Parent(seen), seen.TraceState())
	}
	if seen := handled(context.Background(), Task{}, Completed(nil)); seen.IsValid() {
		t.Fatalf("a task without a trace put the handler in trace %s", seen.TraceID())
	}
}

func TestTaskCarriesMetadataAndTrace(t *testing.T) {
	got := protoToTask(&workerpb.Task{Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state"})
	if len(got.Metadata) != 1 || got.Metadata["owner"] != "billing" || got.TraceParent != "parent" || got.TraceState != "state" {
		t.Fatalf("task for the handler: %+v", got)
	}
}

func TestTaskCarriesItsConcurrencyKey(t *testing.T) {
	got := protoToTask(&workerpb.Task{ConcurrencyKey: "customer-7", ConcurrencyLimit: 2})
	if got.ConcurrencyKey != "customer-7" || got.ConcurrencyLimit != 2 {
		t.Fatalf("task for the handler: %+v", got)
	}
}
