package task

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Create asks for one task of a batch. What else a create says is in its Context, as
// for a create that comes alone: the metadata, the deadline and the concurrency key of
// the task, and the trace that it belongs to.
type Create struct {
	Context     context.Context
	Command     domain.Command
	Payload     string
	Priority    int
	Webhook     string
	MaxAttempts int
	// A create has one of these at most.
	IdempotencyKey, DeduplicationKey, TaskID string
	// RunAt is when the task can be claimed; zero means at once.
	RunAt time.Time
	// DelaySeconds is RunAt counted from now. The service makes a RunAt of it, and
	// storage does not look at it.
	DelaySeconds int
	TenantID     string
}

// Created is what became of a Create: its task, which can be one that an earlier
// create has made, or the reason that there is none.
type Created struct {
	Task *domain.Task
	Err  error
}

// This file holds what whoever takes a create checks of its values, and what it
// tells storage about them. The policy of the queue is decided there, together
// with the write: only then does the node know that it leads and holds the latest
// policy.

var (
	// ErrInvalidWebhook refuses a webhook that the server could not call.
	ErrInvalidWebhook = domain.ErrInvalidRequest.Withf("invalid 'webhook' (use an absolute http or https URL)")
	// ErrInvalidMaxDeferrals refuses a negative bound of the deferrals.
	ErrInvalidMaxDeferrals = domain.ErrInvalidRequest.Withf("invalid 'maxDeferrals' (must be >= 0; 0 means the default of the server)")
)

// CheckWebhook requires that the webhook of a new task is an absolute http(s)
// URL. An empty one means that the task has none.
func CheckWebhook(webhook string) error {
	if webhook == "" {
		return nil
	}
	u, err := url.Parse(webhook)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ErrInvalidWebhook
	}
	return nil
}

// CheckRequested refuses a bound of the deferrals or metadata that no new task may
// have.
func CheckRequested(maxDeferrals int, metadata map[string]string) error {
	if maxDeferrals < 0 {
		return ErrInvalidMaxDeferrals
	}
	return domain.ValidateMetadata(metadata)
}

type (
	serverAttemptsKey   struct{}
	acceptedPriorityKey struct{}
	singleUseKey        struct{}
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

// WithSingleUseKey says that the idempotency key of a create names something
// that happens once, as the slot of a schedule does. A client that repeats a key
// after its task is gone gets a new task. Here the key has done its work, and
// the create fails with a SpentKeyError.
//
// The store forgets a key with its task. It makes an exception for the key of a slot
// (schedule.SlotKey), because it can tell when a slot is over. Another kind of key
// for a single use needs one of its own.
func WithSingleUseKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleUseKey{}, true)
}

// SingleUseKey reports whether WithSingleUseKey marked the create.
func SingleUseKey(ctx context.Context) bool {
	marked, _ := ctx.Value(singleUseKey{}).(bool)
	return marked
}

// SpentKeyError refuses a create whose key is for a single use and has made a
// task that is no longer stored: its retention is over, or somebody deleted it.
type SpentKeyError struct {
	// TaskID is the task the key has made. It is empty when the key itself is no
	// longer stored either.
	TaskID string
}

func (e *SpentKeyError) Error() string {
	if e.TaskID == "" {
		return "the key was for a single use that is over"
	}
	return fmt.Sprintf("the key has made the task %s, which is no longer stored", e.TaskID)
}
