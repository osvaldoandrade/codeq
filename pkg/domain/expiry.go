package domain

import (
	"context"
	"time"
)

type requestedExpiryKey struct{}

// WithTaskExpiry carries caller intent, never authorization. Storage must verify
// the authenticated tenant's topic policy before accepting an absolute deadline.
func WithTaskExpiry(ctx context.Context, expiresAt time.Time) context.Context {
	return context.WithValue(ctx, requestedExpiryKey{}, expiresAt.UTC())
}

// RequestedTaskExpiry returns the ingress deadline; zero means it was omitted.
func RequestedTaskExpiry(ctx context.Context) time.Time {
	value, _ := ctx.Value(requestedExpiryKey{}).(time.Time)
	return value
}
