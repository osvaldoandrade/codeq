package tracing

import (
	"context"
	"net/http"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	remoteTraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	remoteTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
)

func TestSanitizeEndpointReducesURLsToHostPort(t *testing.T) {
	t.Parallel()
	const hostPort = "collector:4317"
	tests := []struct{ raw, want string }{
		{"", ""},
		{hostPort, hostPort},
		{"  " + hostPort + "/ ", hostPort},
		{"http://" + hostPort, hostPort},
		{"https://" + hostPort + "/v1/path", hostPort},
	}
	for _, tt := range tests {
		if got := sanitizeEndpoint(tt.raw); got != tt.want {
			t.Errorf("sanitizeEndpoint(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestParseSampleRatioFallsBackToZero(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw  string
		want float64
	}{{"", 0}, {" 0.25 ", 0.25}, {"1", 1}, {"not-a-number", 0}}
	for _, tt := range tests {
		if got := ParseSampleRatio(tt.raw); got != tt.want {
			t.Errorf("ParseSampleRatio(%q) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

// The tests below replace the process-wide OpenTelemetry globals, so they do
// not run in parallel.

func TestDisabledSetupStillPropagatesTraceContext(t *testing.T) {
	shutdown, err := Setup(context.Background(), Config{Enabled: false}, nil)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown of disabled tracing: %v", err)
	}

	ctx := ContextWithRemoteParent(context.Background(), remoteTraceParent, "vendor=value")
	span := trace.SpanContextFromContext(ctx)
	if !span.IsRemote() || span.TraceID().String() != remoteTraceID {
		t.Fatalf("remote parent not extracted: remote=%v trace=%s", span.IsRemote(), span.TraceID())
	}

	traceParent, traceState := TraceContextStrings(ctx)
	if traceParent != remoteTraceParent || traceState != "vendor=value" {
		t.Fatalf("TraceContextStrings = %q, %q", traceParent, traceState)
	}

	headers := http.Header{}
	InjectHeaders(ctx, headers)
	if got := headers.Get("traceparent"); got != remoteTraceParent {
		t.Fatalf("injected traceparent = %q, want %q", got, remoteTraceParent)
	}
	InjectHeaders(ctx, nil) // a nil header map is ignored, not a panic
}

func TestContextWithRemoteParentIgnoresEmptyInput(t *testing.T) {
	if _, err := Setup(context.Background(), Config{}, nil); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	ctx := context.Background()
	if got := ContextWithRemoteParent(ctx, "  ", ""); got != ctx {
		t.Fatal("empty trace context must return the original context")
	}
	if span := trace.SpanContextFromContext(ContextWithRemoteParent(ctx, "garbage", "")); span.IsValid() {
		t.Fatal("a malformed traceparent must not produce a valid span context")
	}
}

// A trace context that arrives with a request must not end the trace the request
// is in already: what is malformed counts as absent, each field on its own.
func TestContextWithRemoteParentKeepsWhatItCannotReplace(t *testing.T) {
	if _, err := Setup(context.Background(), Config{}, nil); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if parent, state := TraceContextStrings(context.Background()); parent != "" || state != "" {
		t.Fatalf("a context without a span has the trace context %q, %q", parent, state)
	}
	const other = "00-11111111111111111111111111111111-2222222222222222-00"
	active := ContextWithRemoteParent(context.Background(), remoteTraceParent, "vendor=value")
	for _, tc := range []struct{ name, parent, state, wantParent, wantState string }{
		{"another trace", other, "a=b", other, "a=b"},
		{"another trace without a state", other, "", other, ""},
		{"another trace with a malformed state", other, "no equals sign", other, ""},
		{"surrounded by spaces", " " + other + " ", " a=b ", other, "a=b"},
		{"a malformed parent", "00-1111-2222-01", "a=b", remoteTraceParent, "vendor=value"},
		{"an all-zero trace", "00-00000000000000000000000000000000-2222222222222222-01", "", remoteTraceParent, "vendor=value"},
		{"a state alone", "", "a=b", remoteTraceParent, "vendor=value"},
		{"nothing", "", "", remoteTraceParent, "vendor=value"},
	} {
		if parent, state := TraceContextStrings(ContextWithRemoteParent(active, tc.parent, tc.state)); parent != tc.wantParent || state != tc.wantState {
			t.Errorf("%s: %q, %q; want %q, %q", tc.name, parent, state, tc.wantParent, tc.wantState)
		}
	}
}

// Setup must take its settings from Config alone. The server configuration
// is the one place that reads OTEL_* variables; a second read here used to
// let the generic variable override an explicit CODEQ setting.
func TestSetupIgnoresTheEnvironment(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://should-not-be-used:4317")

	shutdown, err := Setup(context.Background(), Config{Enabled: true, OTLPEndpoint: "127.0.0.1:1", OTLPInsecure: true}, nil)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = shutdown(ctx)
}

func TestEnabledSetupInstallsProviderWithoutDialing(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	// The gRPC exporter connects lazily, so an unreachable collector must not
	// fail or block startup.
	shutdown, err := Setup(context.Background(), Config{Enabled: true, OTLPEndpoint: "http://127.0.0.1:1", OTLPInsecure: true, SampleRatio: 7}, nil)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("tracer provider = %T, want the SDK provider", otel.GetTracerProvider())
	}

	_, span := otel.Tracer("test").Start(context.Background(), "op")
	if !span.SpanContext().IsSampled() {
		t.Fatal("an out-of-range sample ratio must fall back to sampling everything")
	}
	span.End()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // do not wait for an export to a collector that is not there
	_ = shutdown(ctx)
}
