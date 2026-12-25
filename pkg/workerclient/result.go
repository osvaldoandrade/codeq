// Package workerclient is the Go SDK for the codeq worker streaming
// gRPC API. The high-level entry point is Client.Run, which opens a
// long-lived bidirectional stream, authenticates once, and dispatches
// claimed tasks to a user-provided Handler running on a configurable
// number of concurrent slots. Phase 2 of the throughput refactor relies
// on this client to bypass the per-call HTTP middleware tax.
package workerclient

import (
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Task is the unit of work the handler receives. It mirrors the
// server-side domain.Task but exposes only the fields a handler
// usually needs.
type Task struct {
	ID       string
	Command  string
	Payload  []byte
	Priority int
	// Attempts is the number of this delivery: 1 on the first one.
	Attempts int
	// MaxAttempts is how many times the task is delivered at most.
	MaxAttempts int
	// Deferrals is how many deliveries were given back unused, with Defer or
	// Abandon or by the server. None of them is in Attempts.
	Deferrals int
	// MaxDeferrals bounds Deferrals. 0 means the default of the server.
	MaxDeferrals int
	TenantID     string
	Webhook      string
	LeaseUntil   string
	CreatedAt    time.Time
	ExpiresAt    *time.Time
	// Metadata is what the producer says about the task next to its payload.
	// It is the same on every delivery.
	Metadata map[string]string
	// TraceParent and TraceState are the W3C trace context the task was
	// created in, or empty. The context of the handler continues it already;
	// they are here for a handler that passes it on in its own way.
	TraceParent string
	TraceState  string
	// DeadLetter says which task this one was made of, when the server added
	// it to a dead-letter topic. It is nil on every other task.
	DeadLetter *DeadLetter
	// ConcurrencyKey is what the task has in common with other tasks of the
	// queue, of which only so many are in progress at once. It is empty when the
	// producer named none.
	ConcurrencyKey string
	// ConcurrencyLimit is how many that are, when the producer said so and not
	// the topic. 0 otherwise.
	ConcurrencyLimit int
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
}

// resultKind discriminates the ways a handler can dispose of a task.
type resultKind int

const (
	resultCompleted resultKind = iota
	resultFailed
	resultNacked
	resultAbandoned
	resultDeferred
	resultCancelled
)

// Result is what a Handler returns. Construct one with Completed, Failed,
// Cancelled, Nack, Defer, or Abandon — the zero value is invalid and the client
// will reject it.
type Result struct {
	kind         resultKind
	body         map[string]any
	err          string
	delaySeconds int
	backoff      bool
	reason       string
}

// endings are the results that end a task, with the status it then has. The
// others give it back.
var endings = map[resultKind]domain.TaskStatus{
	resultCompleted: domain.StatusCompleted,
	resultFailed:    domain.StatusFailed,
	resultCancelled: domain.StatusCancelled,
}

func (r Result) ends() bool {
	_, ends := endings[r.kind]
	return ends
}

// Completed marks a task done with an optional result payload. The
// payload is JSON-encoded by the server; pass nil for "no payload".
func Completed(body map[string]any) Result {
	return Result{kind: resultCompleted, body: body}
}

// Failed ends a task as failed with a human-readable error, whatever its
// attempts: no retry can help it. The task goes to the dead-letter queue, from
// where an administrator can requeue it. For a run that may succeed the next
// time return Nack.
func Failed(err string) Result {
	return Result{kind: resultFailed, err: err}
}

// Cancelled ends a task that the handler stopped because somebody had asked to
// cancel it: the cause of its context is ErrCancelRequested. The error of the
// task is the reason of the cancel. For any other task the server refuses the
// result, which the client logs, and the task comes back when its lease ends; a
// handler that stops for a reason of its own returns Nack or Defer.
//
// Cancelled needs a server of v0.7.0 or later, as every cancel does.
func Cancelled() Result {
	return Result{kind: resultCancelled}
}

// Nack gives back a task whose run failed: it returns to the queue after
// delaySeconds. The delivery counts, and after the last one, Task.MaxAttempts,
// the task goes to the dead-letter queue with reason as its error.
// delaySeconds<0 is clamped to 0.
func Nack(delaySeconds int, reason string) Result {
	if delaySeconds < 0 {
		delaySeconds = 0
	}
	return Result{kind: resultNacked, delaySeconds: delaySeconds, reason: reason}
}

// NackWithBackoff is Nack with the delay left to the server, which computes it
// from its backoff policy and Task.Attempts. A server older than v0.6.0 does
// not know the request and makes the task claimable at once.
func NackWithBackoff(reason string) Result {
	return Result{kind: resultNacked, backoff: true, reason: reason}
}

// Defer gives back a task the handler did not run, for example because a
// resource it needs is busy: the task returns to the queue after delaySeconds
// and the delivery does not count against Task.MaxAttempts. A task can be
// deferred Task.MaxDeferrals times; after that a Defer counts as a Nack does.
// reason goes to the log of the server. delaySeconds<0 is clamped to 0.
//
// Defer needs a server of v0.6.0 or later. An older one answers an error
// event, which the client logs, and the task comes back when its lease ends.
func Defer(delaySeconds int, reason string) Result {
	return Result{kind: resultDeferred, delaySeconds: max(delaySeconds, 0), reason: reason}
}

// Abandon is Defer without a delay: the task goes straight back to pending,
// another worker can claim it immediately, and the delivery does not count.
// Used by workers that are shutting down cleanly mid-task.
func Abandon() Result {
	return Result{kind: resultAbandoned}
}
