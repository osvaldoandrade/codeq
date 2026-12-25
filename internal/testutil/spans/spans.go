// Package spans lets a test see the spans the code under test records.
package spans

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// A W3C trace context for tests, as a client sends it.
const (
	TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	TraceState  = "vendor=value"
	// TraceID and SpanID are the parts of TraceParent.
	TraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	SpanID  = "00f067aa0ba902b7"
)

// Record installs a tracer provider that keeps every span in memory, for the
// time of one test, and returns the exporter that has them. The provider is
// global to the process, so the test must not run in parallel with others, and
// a goroutine that an earlier test left running records here too: look at the
// spans of the own trace only (InTrace).
func Record(tb testing.TB) *tracetest.InMemoryExporter {
	tb.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	install(tb, provider)
	tb.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	return exporter
}

// InTrace returns the recorded spans of the trace with the given ID, in the
// order they ended.
func InTrace(recorded *tracetest.InMemoryExporter, traceID string) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, span := range recorded.GetSpans() {
		if span.SpanContext.TraceID().String() == traceID {
			out = append(out, span)
		}
	}
	return out
}

// Discard installs a tracer provider that records nothing, for the time of one
// test: the state of a program that has not set one up.
func Discard(tb testing.TB) {
	tb.Helper()
	install(tb, noop.NewTracerProvider())
}

func install(tb testing.TB, provider trace.TracerProvider) {
	tb.Helper()
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	tb.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})
}

// Parent returns the traceparent of the span context sc.
func Parent(sc trace.SpanContext) string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(trace.ContextWithSpanContext(context.Background(), sc), carrier)
	return carrier.Get("traceparent")
}
