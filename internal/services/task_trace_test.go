package services

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// createSpan returns the span of the create that made the task id.
func createSpan(t *testing.T, recorded *tracetest.InMemoryExporter, id string) tracetest.SpanStub {
	t.Helper()
	for _, span := range recorded.GetSpans() {
		for _, attr := range span.Attributes {
			if span.Name == "codeq.task.create" && attr.Key == "codeq.task_id" && attr.Value.AsString() == id {
				return span
			}
		}
	}
	t.Fatalf("no codeq.task.create span for task %s", id)
	return tracetest.SpanStub{}
}

// TestCreateKeepsTheTraceOfItsRequest: a task keeps the trace context that was
// active when its create arrived, whether or not this server records spans. A
// create without one keeps the span of the create itself, if there is any.
func TestCreateKeepsTheTraceOfItsRequest(t *testing.T) {
	background := context.Background()
	remote := func() context.Context {
		return tracing.ContextWithRemoteParent(background, spans.TraceParent, spans.TraceState)
	}
	expect := func(t *testing.T, task *domain.Task, parent, state string) {
		t.Helper()
		if task.TraceParent != parent || task.TraceState != state {
			t.Fatalf("task keeps %q %q, want %q %q", task.TraceParent, task.TraceState, parent, state)
		}
	}

	t.Run("server without spans", func(t *testing.T) {
		spans.Discard(t)
		f := newDeliveryFixture(t)
		expect(t, f.held(remote(), t, 1), spans.TraceParent, spans.TraceState)
		expect(t, f.held(background, t, 1), "", "")
	})
	t.Run("server with spans", func(t *testing.T) {
		recorded := spans.Record(t)
		f := newDeliveryFixture(t)

		task := f.held(remote(), t, 1)
		expect(t, task, spans.TraceParent, spans.TraceState)
		if created := createSpan(t, recorded, task.ID); created.Parent.SpanID().String() != spans.SpanID {
			t.Fatalf("the create hangs below %s, want the span of the client", created.Parent.SpanID())
		}

		// The HTTP middleware runs a request in a span below the client's.
		ctx, request := otel.Tracer("test").Start(remote(), "HTTP POST")
		task = f.held(ctx, t, 1)
		request.End()
		if request.SpanContext().TraceID().String() != spans.TraceID {
			t.Fatal("the request left the trace of the client")
		}
		expect(t, task, spans.Parent(request.SpanContext()), spans.TraceState)

		task = f.held(background, t, 1)
		expect(t, task, spans.Parent(createSpan(t, recorded, task.ID).SpanContext), "")
	})
}
