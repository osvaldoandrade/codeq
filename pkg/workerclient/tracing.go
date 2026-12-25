package workerclient

import (
	"cmp"
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	tracerName = "codeq/workerclient"
	handleSpan = "codeq.task.handle"
)

// handle runs h on one task, inside a span of its own that continues the trace
// the task was created in. The span of a run that failed says so, whether or
// not the task is retried.
func (s *session) handle(ctx context.Context, h Handler, t Task) Result {
	ctx, span := s.tracer.Start(inTraceOf(ctx, t), handleSpan,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("codeq.task_id", t.ID),
			attribute.String("codeq.command", t.Command),
			attribute.String("codeq.tenant_id", t.TenantID),
			attribute.Int("codeq.attempts", t.Attempts),
		),
	)
	defer span.End()
	res := h(ctx, t)
	if res.kind == resultFailed || res.kind == resultNacked {
		span.SetStatus(codes.Error, cmp.Or(res.err, res.reason))
	}
	return res
}

// inTraceOf returns ctx in the trace that t was created in, or ctx as it is
// when t has no trace context. The fields hold W3C values by contract, so this
// does not depend on the propagator the program has set, if it has set one.
func inTraceOf(ctx context.Context, t Task) context.Context {
	if t.TraceParent == "" {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
		"traceparent": t.TraceParent,
		"tracestate":  t.TraceState,
	})
}
