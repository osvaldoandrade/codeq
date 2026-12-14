package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// resetTracingGlobals puts the process-wide OpenTelemetry state back to its
// zero value so the test observes what NewApplication installs, not what an
// earlier test left behind.
func resetTracingGlobals(t *testing.T) {
	t.Helper()
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})
}

func shutdownApplication(t *testing.T, app *Application) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.TracingShutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// With tracingEnabled the server must install a real tracer provider. The
// wiring was once dropped in a refactor: the middleware stayed, no span was
// ever exported, and nothing failed.
func TestTracingEnabledInstallsAnExportingProvider(t *testing.T) {
	resetTracingGlobals(t)
	cfg := newTopicPebbleConfig(t, t.TempDir())
	cfg.TracingEnabled = true
	cfg.TracingOtlpEndpoint = "127.0.0.1:1" // nothing listens; setup must not block or fail
	cfg.TracingOtlpInsecure = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("tracer provider = %T, want the SDK provider", otel.GetTracerProvider())
	}
	shutdownApplication(t, app)
}

// With tracing disabled the server still propagates W3C trace context, so a
// caller's trace continues through task webhooks.
func TestTracingDisabledStillPropagatesTraceContext(t *testing.T) {
	resetTracingGlobals(t)
	cfg := newTopicPebbleConfig(t, t.TempDir())
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	defer shutdownApplication(t, app)

	const traceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	incoming := http.Header{}
	incoming.Set("traceparent", traceParent)
	ctx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.HeaderCarrier(incoming))
	if !trace.SpanContextFromContext(ctx).IsValid() {
		t.Fatal("the incoming traceparent was not extracted; no propagator is installed")
	}
	outgoing := http.Header{}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(outgoing))
	if got := outgoing.Get("traceparent"); got != traceParent {
		t.Fatalf("outgoing traceparent = %q, want %q", got, traceParent)
	}
}
