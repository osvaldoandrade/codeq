package domain

import "context"

type requestedMaxDeferralsKey struct{}

// WithMaxDeferrals carries the maxDeferrals of a create to storage, the way
// WithTaskExpiry carries its deadline. Zero leaves ctx as it is: the task
// follows the default of the server.
func WithMaxDeferrals(ctx context.Context, maxDeferrals int) context.Context {
	if maxDeferrals == 0 {
		return ctx
	}
	return context.WithValue(ctx, requestedMaxDeferralsKey{}, maxDeferrals)
}

// RequestedMaxDeferrals returns the maxDeferrals of the create, or zero when
// it names none.
func RequestedMaxDeferrals(ctx context.Context) int {
	value, _ := ctx.Value(requestedMaxDeferralsKey{}).(int)
	return value
}
