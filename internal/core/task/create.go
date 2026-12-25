package task

import "context"

// This file holds what whoever takes a create tells storage about its values.
// The policy of the queue is decided there, together with the write: only then
// does the node know that it leads and holds the latest policy.

type (
	serverAttemptsKey   struct{}
	acceptedPriorityKey struct{}
)

// WithServerAttempts says that the maxAttempts of a create is the default of
// the server. The client named none, so the topic of the queue may replace it.
func WithServerAttempts(ctx context.Context) context.Context {
	return context.WithValue(ctx, serverAttemptsKey{}, true)
}

// ServerAttempts reports whether WithServerAttempts marked the create.
func ServerAttempts(ctx context.Context) bool {
	marked, _ := ctx.Value(serverAttemptsKey{}).(bool)
	return marked
}

// WithAcceptedPriority says that the priority of a create was accepted before
// and is not to be held against the priorityTiers of the queue again. A
// schedule creates its tasks this way: nobody hears of a refusal there, and the
// slot would be tried again forever.
func WithAcceptedPriority(ctx context.Context) context.Context {
	return context.WithValue(ctx, acceptedPriorityKey{}, true)
}

// AcceptedPriority reports whether WithAcceptedPriority marked the create.
func AcceptedPriority(ctx context.Context) bool {
	marked, _ := ctx.Value(acceptedPriorityKey{}).(bool)
	return marked
}
