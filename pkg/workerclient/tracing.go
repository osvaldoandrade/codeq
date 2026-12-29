package workerclient

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	tracerName = "codeq/workerclient"
	handleSpan = "codeq.task.handle"
)

// invoke runs the handler for a task and puts what it returns into e. The handler
// runs inside a span of its own that continues the trace the task was created in. The
// span of a run that failed says so, whether or not the task is retried.
func (r *run) invoke(e *ending) {
	t := e.of.task
	ctx, span := r.tracer.Start(e.of.ctx, handleSpan, asConsumer,
		trace.WithAttributes(
			attribute.String("codeq.task_id", t.ID),
			attribute.String("codeq.command", t.Command),
			attribute.String("codeq.tenant_id", t.TenantID),
			attribute.Int("codeq.attempts", t.Attempts),
		),
	)
	defer span.End()
	defer func() {
		if e.tell.failed() {
			span.SetStatus(codes.Error, e.tell.reason)
		}
	}()
	// This is what stays when the handler ends its goroutine, as a test does that
	// fails.
	e.tell, e.why = outcome{kind: resultNackedWithBackoff, reason: gone}, errGone
	defer func() {
		if p := recover(); p != nil {
			e.crashed(fmt.Sprintf("the handler panicked: %v", p))
			r.log.Error("workerclient: a handler panicked", e.of.attrs(e.why, "stack", string(debug.Stack()))...)
		}
	}()
	e.tell, e.why = r.handler(ctx, t).outcome()
}

// asConsumer is what every span of a handler begins with.
var asConsumer = trace.WithSpanKind(trace.SpanKindConsumer)

// gone is the reason of a task whose handler has ended its goroutine.
const gone = "the handler ended its goroutine and did not return"

var errGone = errors.New(gone)

// crashed makes e the ending of a task whose handler has not returned a Result.
func (e *ending) crashed(how string) {
	e.tell = outcome{kind: resultNackedWithBackoff, reason: shortened(how)}
	e.why = fmt.Errorf("%s", how)
}

// inTraceOf returns ctx in the trace that t was created in, or ctx as it is
// when t has no trace context. The fields hold W3C values by contract, so this
// does not depend on the propagator the program has set, if it has set one.
func inTraceOf(ctx context.Context, t *Task) context.Context {
	if t.TraceParent == "" {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
		"traceparent": t.TraceParent,
		"tracestate":  t.TraceState,
	})
}
