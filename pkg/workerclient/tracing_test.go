package workerclient

import (
	"context"
	"maps"
	"testing"
	"testing/synctest"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
)

// handled lets a worker run a handler that returns res for task, and returns the span
// context that the handler saw. ctx is that of Run.
func handled(ctx context.Context, t *testing.T, cfg Config, task Task, res Result) trace.SpanContext {
	t.Helper()
	var seen trace.SpanContext
	synctest.Test(t, func(t *testing.T) {
		q := newQueue()
		q.put(task)
		w := q.client(t, cfg)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := w.Run(ctx, func(ctx context.Context, _ Task) Result {
			seen = trace.SpanContextFromContext(ctx)
			cancel()
			return res
		}); err != nil {
			t.Error(err)
		}
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	return seen
}

// With a tracer provider set, the span of a handler is a child of the span that created
// the task, names the task, and says whether the run failed.
func TestAHandlerRunsInASpanOfItsTask(t *testing.T) {
	recorded := spans.Record(t)
	task := Task{ID: "t-1", Command: "render", TenantID: "tenant-a", Attempts: 1, TraceParent: spans.TraceParent, TraceState: spans.TraceState}
	// The program that runs the client is in a trace of its own.
	ctx, program := otel.Tracer("test").Start(context.Background(), "program")
	defer program.End()

	for name, c := range map[string]struct {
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
		"without a result":        {Result{}, codes.Error, errMissingResult.Error()},
	} {
		recorded.Reset()
		seen := handled(ctx, t, Config{}, task, c.result)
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
		if span.Status.Code != c.status || span.Status.Description != c.text {
			t.Errorf("%s: status %v, want %v %q", name, span.Status, c.status, c.text)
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

	// A task without a trace, or with one that cannot be read, leaves the handler in the
	// trace of the program.
	for _, parent := range []string{"", "garbage"} {
		if seen := handled(ctx, t, Config{}, Task{ID: "t-2", TraceParent: parent}, Completed(nil)); seen.TraceID() != program.SpanContext().TraceID() {
			t.Errorf("traceParent %q: the handler is in trace %s, want the one of the program", parent, seen.TraceID())
		}
	}
}

// Without a provider nothing is recorded, and what the handler calls still carries the
// trace of the task, as it was created.
func TestAHandlerGetsTheTraceWithoutAProvider(t *testing.T) {
	spans.Discard(t)
	seen := handled(context.Background(), t, Config{}, Task{ID: "t-1", TraceParent: spans.TraceParent, TraceState: spans.TraceState}, Completed(nil))
	if spans.Parent(seen) != spans.TraceParent || seen.TraceState().String() != spans.TraceState {
		t.Fatalf("the handler saw %q %q, want the trace context of the task", spans.Parent(seen), seen.TraceState())
	}
	if seen := handled(context.Background(), t, Config{}, Task{ID: "t-1"}, Completed(nil)); seen.IsValid() {
		t.Fatalf("a task without a trace put the handler in trace %s", seen.TraceID())
	}
}

// The provider in the settings has the spans, and not that of the process.
func TestTheTracerProviderOfAClient(t *testing.T) {
	global := spans.Record(t)
	own := tracetest.NewInMemoryExporter()
	cfg := Config{TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(own))}
	handled(context.Background(), t, cfg, Task{ID: "t-1", TraceParent: spans.TraceParent}, Completed(nil))
	if got, other := spans.InTrace(own, spans.TraceID), spans.InTrace(global, spans.TraceID); len(got) != 1 || len(other) != 0 {
		t.Errorf("the provider in the settings has %d spans, and that of the process %d", len(got), len(other))
	}
}
