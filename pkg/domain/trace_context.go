package domain

import "context"

type taskTraceContextKey struct{}

// taskTraceContext is the pair of W3C values a task keeps.
type taskTraceContext struct{ parent, state string }

// WithTaskTraceContext carries the W3C trace context a new task keeps to
// storage, the way WithMaxDeferrals carries its bound. Without a traceParent
// there is no trace context, whatever traceState says, and ctx stays as it is.
func WithTaskTraceContext(ctx context.Context, traceParent, traceState string) context.Context {
	if traceParent == "" {
		return ctx
	}
	return context.WithValue(ctx, taskTraceContextKey{}, taskTraceContext{parent: traceParent, state: traceState})
}

// TaskTraceContext returns the trace context for the new task, or two empty
// strings when it has none.
func TaskTraceContext(ctx context.Context) (traceParent, traceState string) {
	value, _ := ctx.Value(taskTraceContextKey{}).(taskTraceContext)
	return value.parent, value.state
}
