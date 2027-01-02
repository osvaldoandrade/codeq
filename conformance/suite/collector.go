package suite

import (
	"context"
	"net"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/trace"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// Span is what a server says about one of its spans.
type Span struct {
	Name    string
	Context trace.SpanContext
	// Parent has the ID of the span above this one.
	Parent trace.SpanID
}

// Collector receives the spans of a server over OTLP.
type Collector struct {
	collectorv1.UnimplementedTraceServiceServer
	addr string

	mu    sync.Mutex
	spans []Span
}

// NewCollector starts a Collector, which runs until the test ends.
func NewCollector(t *testing.T) *Collector {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // it lasts as long as the test
	if err != nil {
		t.Fatal(err)
	}
	c, server := &Collector{addr: listener.Addr().String()}, grpc.NewServer()
	collectorv1.RegisterTraceServiceServer(server, c)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return c
}

// Trace makes a server send its spans to the collector.
func (c *Collector) Trace(settings *node.Settings) {
	settings.TracingEnabled, settings.TracingOtlpEndpoint, settings.TracingOtlpInsecure = true, c.addr, true
}

// Export keeps the spans of a request.
func (c *Collector) Export(_ context.Context, req *collectorv1.ExportTraceServiceRequest) (*collectorv1.ExportTraceServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, resource := range req.GetResourceSpans() {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				c.spans = append(c.spans, Span{
					Name: span.GetName(),
					Context: trace.NewSpanContext(trace.SpanContextConfig{
						TraceID: trace.TraceID(span.GetTraceId()), SpanID: trace.SpanID(span.GetSpanId()), TraceFlags: trace.FlagsSampled,
					}),
					Parent: parentOf(span.GetParentSpanId()),
				})
			}
		}
	}
	return &collectorv1.ExportTraceServiceResponse{}, nil
}

// parentOf returns no ID for a span without one above it.
func parentOf(id []byte) (parent trace.SpanID) {
	copy(parent[:], id)
	return parent
}

// Spans returns the spans that came in so far.
func (c *Collector) Spans() []Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Span(nil), c.spans...)
}
