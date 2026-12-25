package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
)

// serveTraced sends one request with header through mw and returns the span
// context its handler sees.
func serveTraced(t *testing.T, mw gin.HandlerFunc, header map[string]string) trace.SpanContext {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	var seen trace.SpanContext
	engine.GET("/tasks/:id", mw, func(c *gin.Context) {
		seen = trace.SpanContextFromContext(c.Request.Context())
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodGet, "/tasks/t-1", nil)
	for name, value := range header {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d", rec.Code)
	}
	return seen
}

// TestTraceContextMiddlewareReadsTheHeaders: a server that records no spans
// passes on what the client sent, and nothing for a request without a trace or
// with a malformed one.
func TestTraceContextMiddlewareReadsTheHeaders(t *testing.T) {
	spans.Discard(t)
	mw := TraceContextMiddleware()
	got := serveTraced(t, mw, map[string]string{"traceparent": spans.TraceParent, "tracestate": spans.TraceState})
	if spans.Parent(got) != spans.TraceParent || got.TraceState().String() != spans.TraceState {
		t.Fatalf("the handler sees %q %q, want the trace context of the request", spans.Parent(got), got.TraceState())
	}
	for name, header := range map[string]map[string]string{
		"no header":             nil,
		"malformed traceparent": {"traceparent": "garbage", "tracestate": spans.TraceState},
		"tracestate alone":      {"tracestate": spans.TraceState},
	} {
		if got := serveTraced(t, mw, header); got.IsValid() {
			t.Errorf("%s: the handler sees the trace %s", name, got.TraceID())
		}
	}
}

// TestTracingMiddlewareRunsTheRequestInASpan: on a server that records spans
// the handler sees a span of the request, below the one of the client.
func TestTracingMiddlewareRunsTheRequestInASpan(t *testing.T) {
	recorded := spans.Record(t)
	got := serveTraced(t, TracingMiddleware("codeq"), map[string]string{"traceparent": spans.TraceParent})
	all := spans.InTrace(recorded, spans.TraceID)
	if len(all) != 1 || all[0].Name != "HTTP GET /tasks/:id" || spans.Parent(all[0].Parent) != spans.TraceParent {
		t.Fatalf("in the trace of the client %+v, want the span of the request below the one of the client", all)
	}
	if spans.Parent(got) != spans.Parent(all[0].SpanContext) {
		t.Fatalf("the handler sees %q, want the span of the request", spans.Parent(got))
	}
}
