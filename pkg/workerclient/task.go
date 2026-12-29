package workerclient

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Task is a task as its handler gets it.
type Task struct {
	ID      string
	Command string
	// Payload is the JSON value that the producer gave the task.
	Payload  []byte
	Priority int
	// Attempts is the number of this delivery: 1 for the first one. A delivery
	// that was given back unused, with Defer or by the server, does not count.
	Attempts int
	// MaxAttempts is how many times the task is delivered at most.
	MaxAttempts int
	// Deferrals is how many deliveries were given back unused.
	Deferrals int
	// MaxDeferrals bounds Deferrals. 0 means the default of the server.
	MaxDeferrals int
	TenantID     string
	Webhook      string
	// LeaseUntil is when the lease of the task ended as it was delivered.
	//
	// Deprecated: the client renews the lease, so this is never the time at which
	// it ends. v1.0.0 removes LeaseUntil.
	LeaseUntil string
	CreatedAt  time.Time
	// ExpiresAt is the absolute deadline of the task. Most tasks have none.
	ExpiresAt *time.Time
	// Metadata is what the producer says about the task next to its payload. It is
	// the same on every delivery.
	Metadata map[string]string
	// TraceParent and TraceState are the W3C trace context that the task was
	// created in, or empty. The context of the handler continues it already.
	TraceParent string
	TraceState  string
	// DeadLetter says which task this one was made of, when the server added it to
	// a dead-letter topic. It is nil on every other task.
	DeadLetter *DeadLetter
	// ConcurrencyKey is what the task has in common with other tasks of the queue,
	// of which only so many are in progress at once. It is empty when the producer
	// named none.
	ConcurrencyKey string
	// ConcurrencyLimit is how many that are, when the producer said so and not the
	// topic. 0 otherwise.
	ConcurrencyLimit int
	// MessageID is the ID of the message that became this task, and Subscription the
	// subscription of the topic that got it. The tasks of the other subscriptions have
	// the same MessageID. Both are empty for a task that nobody published to a topic.
	MessageID    string
	Subscription string

	// run and delivery say which delivery of the task this is, for its progress. A Task
	// that a test has made has no run. They do not lead to the tasks that were claimed
	// with this one, so a program that keeps a Task keeps nothing of those.
	run      *run
	delivery uint64
}

// DeadLetter is a task that failed in another queue of the tenant. It is still
// there, until it is requeued, deleted or its retention ends.
type DeadLetter struct {
	SourceCommand string
	TaskID        string
	// Attempts is how often that task was delivered.
	Attempts int
	// Error is why it failed.
	Error    string
	FailedAt time.Time
	// Path is there when that task had a DeadLetter itself: the queues that the
	// payload was in before SourceCommand, the first one first.
	Path []string
}

// ReportProgress stores v, encoded as JSON, as the progress of the task. Whoever
// reads the task sees it until the next report replaces it. The call waits for the
// server, which writes the value to its disk, so report what a person wants to
// follow and not every step. It gives up when ctx ends, and after 15 seconds without
// an answer. An error changes nothing about the task.
//
// On a Task that does not come from a Client it does nothing, so a handler can be
// tested without a server.
func (t Task) ReportProgress(ctx context.Context, v any) error {
	value, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("workerclient: the progress cannot be encoded: %w", err)
	}
	if t.run == nil {
		return nil
	}
	if err := t.run.held.of(&t).report(ctx, value); err != nil {
		return named(fmt.Errorf("report the progress: %w", err))
	}
	return nil
}

// taskOf returns the task that the HTTP API has answered with.
func taskOf(t *domain.Task) Task {
	task := Task{
		ID:               t.ID,
		Command:          string(t.Command),
		Payload:          []byte(t.Payload),
		Priority:         t.Priority,
		Attempts:         t.Attempts,
		MaxAttempts:      t.MaxAttempts,
		Deferrals:        t.Deferrals,
		MaxDeferrals:     t.MaxDeferrals,
		TenantID:         t.TenantID,
		Webhook:          t.Webhook,
		LeaseUntil:       t.LeaseUntil,
		CreatedAt:        t.CreatedAt,
		ExpiresAt:        t.ExpiresAt,
		Metadata:         t.Metadata,
		TraceParent:      t.TraceParent,
		TraceState:       t.TraceState,
		ConcurrencyKey:   t.ConcurrencyKey,
		ConcurrencyLimit: t.ConcurrencyLimit,
		MessageID:        t.MessageID,
		Subscription:     t.Subscription,
	}
	if origin := t.DeadLetter; origin != nil {
		task.DeadLetter = &DeadLetter{
			SourceCommand: string(origin.SourceCommand),
			TaskID:        origin.TaskID,
			Attempts:      origin.Attempts,
			Error:         origin.Error,
			FailedAt:      origin.FailedAt,
		}
		for _, queue := range origin.Path {
			task.DeadLetter.Path = append(task.DeadLetter.Path, string(queue))
		}
	}
	return task
}
