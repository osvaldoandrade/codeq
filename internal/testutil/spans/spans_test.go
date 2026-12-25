package spans

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func TestRecordKeepsTheSpansOfOneTest(t *testing.T) {
	before := otel.GetTracerProvider()
	t.Run("recorded", func(t *testing.T) {
		recorded := Record(t)
		ctx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.MapCarrier{"traceparent": TraceParent, "tracestate": TraceState})
		_, span := otel.Tracer("test").Start(ctx, "op")
		_, stray := otel.Tracer("test").Start(context.Background(), "op") // what an earlier test left running
		stray.End()
		span.End()
		got := InTrace(recorded, TraceID)
		if len(got) != 1 || got[0].Name != "op" || got[0].Parent.TraceID().String() != TraceID || got[0].Parent.SpanID().String() != SpanID {
			t.Fatalf("in the trace %+v, want the one span below the remote parent", got)
		}
		if Parent(got[0].Parent) != TraceParent || Parent(span.SpanContext()) == TraceParent {
			t.Fatalf("traceparent of the parent %q and of the span %q", Parent(got[0].Parent), Parent(span.SpanContext()))
		}
	})
	t.Run("discarded", func(t *testing.T) {
		Discard(t)
		if _, span := otel.Tracer("test").Start(context.Background(), "op"); span.IsRecording() || span.SpanContext().IsValid() {
			t.Fatal("a program without a provider records spans")
		}
	})
	if otel.GetTracerProvider() != before {
		t.Fatal("the provider of the process was not put back")
	}
}
