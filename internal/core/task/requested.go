package task

import (
	"context"
	"time"
)

// This file has what a create asks for beyond the parameters of the ports. It goes to
// storage in the context of the create. It is what the client wants and no
// authorization: storage holds it to the policy of the queue.

type (
	concurrencyKey  struct{}
	maxDeferralsKey struct{}
	expiryKey       struct{}
	metadataKey     struct{}
	traceContextKey struct{}
)

type concurrency struct {
	key   string
	limit int
}

// WithConcurrency carries the concurrency fields of a create. Without a key and a
// limit it leaves ctx as it is.
func WithConcurrency(ctx context.Context, key string, limit int) context.Context {
	if key == "" && limit == 0 {
		return ctx
	}
	return context.WithValue(ctx, concurrencyKey{}, concurrency{key: key, limit: limit})
}

// RequestedConcurrency returns the concurrency fields of the create, or "" and zero
// when it has none.
func RequestedConcurrency(ctx context.Context) (key string, limit int) {
	value, _ := ctx.Value(concurrencyKey{}).(concurrency)
	return value.key, value.limit
}

// WithMaxDeferrals carries the maxDeferrals of a create. Zero leaves ctx as it is: the
// task follows the default of the server.
func WithMaxDeferrals(ctx context.Context, maxDeferrals int) context.Context {
	if maxDeferrals == 0 {
		return ctx
	}
	return context.WithValue(ctx, maxDeferralsKey{}, maxDeferrals)
}

// RequestedMaxDeferrals returns the maxDeferrals of the create, or zero when it names
// none.
func RequestedMaxDeferrals(ctx context.Context) int {
	value, _ := ctx.Value(maxDeferralsKey{}).(int)
	return value
}

// WithExpiry carries the absolute deadline of a create. Storage must verify the topic
// policy of the authenticated tenant before it accepts one.
func WithExpiry(ctx context.Context, expiresAt time.Time) context.Context {
	return context.WithValue(ctx, expiryKey{}, expiresAt.UTC())
}

// RequestedExpiry returns the deadline of the create, or zero when it has none.
func RequestedExpiry(ctx context.Context) time.Time {
	value, _ := ctx.Value(expiryKey{}).(time.Time)
	return value
}

// WithMetadata carries the metadata of a create. Without an entry it leaves ctx as it is.
func WithMetadata(ctx context.Context, metadata map[string]string) context.Context {
	if len(metadata) == 0 {
		return ctx
	}
	return context.WithValue(ctx, metadataKey{}, metadata)
}

// RequestedMetadata returns the metadata of the create, or nil when it has none.
func RequestedMetadata(ctx context.Context) map[string]string {
	value, _ := ctx.Value(metadataKey{}).(map[string]string)
	return value
}

// traceContext is the pair of W3C values a task keeps.
type traceContext struct{ parent, state string }

// WithTraceContext carries the W3C trace context that a new task keeps. Without a
// traceParent there is no trace context, whatever traceState says, and ctx stays as it is.
func WithTraceContext(ctx context.Context, traceParent, traceState string) context.Context {
	if traceParent == "" {
		return ctx
	}
	return context.WithValue(ctx, traceContextKey{}, traceContext{parent: traceParent, state: traceState})
}

// TraceContext returns the trace context for the new task, or two empty strings when it
// has none.
func TraceContext(ctx context.Context) (traceParent, traceState string) {
	value, _ := ctx.Value(traceContextKey{}).(traceContext)
	return value.parent, value.state
}
