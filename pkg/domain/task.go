package domain

import (
	"encoding"
	"encoding/json"
	"time"
)

// Command names the kind of work a task asks for. It selects the queue the
// task waits in and the workers that may claim it.
type Command string

// Commands used by the first producers of codeq. Any name ValidCommand accepts
// can be a Command; these two exist as constants for the code that names them.
const (
	CmdGenerateMaster   Command = "GENERATE_MASTER"
	CmdGenerateCreative Command = "GENERATE_CREATIVE"
)

// TaskStatus is the lifecycle state of a task.
type TaskStatus string

// A task is PENDING until claimed and IN_PROGRESS while a worker holds its
// lease. It ends COMPLETED with a result, or FAILED, with a result that says so
// or after its last delivery. A FAILED task waits in the dead-letter queue,
// from where an administrator can requeue it. A task that somebody withdrew
// ends with StatusCancelled (ADR 0019).
const (
	StatusPending    TaskStatus = "PENDING"
	StatusInProgress TaskStatus = "IN_PROGRESS"
	StatusCompleted  TaskStatus = "COMPLETED"
	StatusFailed     TaskStatus = "FAILED"
	StatusCancelled  TaskStatus = "CANCELLED"
)

// Finished reports whether the status is an end: no worker gets a task with it.
func (s TaskStatus) Finished() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// TaskLocation records the queue structure a task was last written to. It is
// a hint for targeted admin cleanup and is not authoritative.
type TaskLocation string

// The values keep the names of the structures of the original Redis backend;
// they are part of the stored task format.
const (
	LocationPending    TaskLocation = "PENDING_LIST"
	LocationDelayed    TaskLocation = "DELAYED_ZSET"
	LocationInProgress TaskLocation = "INPROG_SET"
	LocationDLQ        TaskLocation = "DLQ_SET"
	LocationNone       TaskLocation = "NONE"
)

// Task is one unit of work: what to run (Command, Payload), how urgently
// (Priority), who holds it (WorkerID, LeaseUntil) and how it has fared so far
// (Status, Attempts, Error).
type Task struct {
	ID       string  `json:"id"`
	Command  Command `json:"command"`
	Payload  string  `json:"payload"` // JSON string opaco
	Priority int     `json:"priority,omitempty"`
	Webhook  string  `json:"webhook,omitempty"`
	// Metadata is what the producer says about the task next to its payload,
	// such as an owner or a correlation ID (ValidateMetadata has its bounds).
	// It never changes: every reader and every worker gets it as it was
	// created, and a listing can be filtered by it.
	Metadata map[string]string `json:"metadata,omitempty"`
	// TraceParent and TraceState are the W3C trace context the task was
	// created in: the one its create names, or the one of that request. The
	// worker and the result callback continue it. Both are kept whether or not
	// this server records spans itself.
	TraceParent string     `json:"traceParent,omitempty"`
	TraceState  string     `json:"traceState,omitempty"`
	Status      TaskStatus `json:"status"`
	// lastKnownLocation is a hint for targeted admin cleanup; it is not authoritative.
	LastKnownLocation TaskLocation `json:"lastKnownLocation,omitempty"`
	WorkerID          string       `json:"workerId,omitempty"`
	LeaseUntil        string       `json:"leaseUntil,omitempty"` // RFC3339
	// ClaimedAt is when the worker that holds the task claimed it.
	ClaimedAt *time.Time `json:"claimedAt,omitempty"`
	// Attempts is how many times the task was delivered. A claim adds one, so
	// on a claimed task it is the number of the delivery in hand; a nack and
	// an expired lease add nothing (ADR 0016).
	Attempts int `json:"attempts,omitempty"`
	// MaxAttempts is how many times the task is delivered at most. A delivery
	// that fails when Attempts has reached it dead-letters the task.
	MaxAttempts int `json:"maxAttempts,omitempty"`
	// Deferrals is how many deliveries were given back unused, by a defer, an
	// abandon or the server. Each one was taken off Attempts again.
	Deferrals int `json:"deferrals,omitempty"`
	// MaxDeferrals bounds Deferrals; past it a delivery that is given back
	// unused counts like any other. Zero means the default of the server.
	MaxDeferrals int    `json:"maxDeferrals,omitempty"`
	Error        string `json:"error,omitempty"`
	ResultKey    string `json:"resultKey,omitempty"`
	TenantID     string `json:"tenantId,omitempty"` // Tenant isolation
	// CancelRequestedAt is when somebody asked to cancel the task while a
	// worker held it, and CancelReason is why. The worker is told and decides
	// how the task ends, so a COMPLETED or a FAILED task can have both. A task
	// that was cancelled while it waited has neither: its Error is the reason.
	CancelRequestedAt *time.Time `json:"cancelRequestedAt,omitempty"`
	CancelReason      string     `json:"cancelReason,omitempty"`
	// DeduplicationKey collapses creates of the same (tenant, command, key)
	// into this task while it waits to be claimed; see ADR 0004.
	DeduplicationKey string `json:"deduplicationKey,omitempty"`
	// ConcurrencyKey names what the task shares a limit with: the tasks of its
	// tenant and command with the same key. The task starts when fewer than
	// ConcurrencyLimit of them are in progress. Without a limit of its own the
	// maxInFlightPerKey of the topic applies, and without that the limit is 1.
	// On a topic with ordered they run one at a time, in the order of their
	// creation (ADR 0021).
	ConcurrencyKey   string    `json:"concurrencyKey,omitempty"`
	ConcurrencyLimit int       `json:"concurrencyLimit,omitempty"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	// FinishedAt is when the task ended. A task that has it is in the finished
	// index of its queue and can be listed (ADR 0020). One that ended before
	// the cluster kept that index has none.
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	// ExpiresAt is immutable for opt-in absolute-expiry topics; absent on legacy tasks.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	// Progress is the last JSON value reported by the worker holding the
	// lease. It is kept across nack, abandon and retries; absent until the
	// first report.
	Progress json.RawMessage `json:"progress,omitempty"`
	// DeadLetter says which task this one was made of. It is absent on a task
	// that a producer or a schedule created.
	DeadLetter *DeadLetter `json:"deadLetter,omitempty"`
	// MessageID and Subscription are there on the copy of a message that was
	// published to a topic (ADR 0025): the ID of the message, and the name of the
	// subscription the copy is for.
	MessageID    string `json:"messageId,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	// Recipients names every subscription the message was for. The copies of one
	// inner list were stored together, and the lists one after the other. A
	// repeated publish finds in it what is left to do. A claim returns the task
	// without it.
	Recipients [][]string `json:"recipients,omitempty"`
	// AttemptLog holds the last attempts that ended, the oldest first. It
	// survives a requeue from the dead-letter queue. A claim returns the task
	// without it.
	AttemptLog []Attempt `json:"attemptLog,omitempty"`
}

var (
	_ encoding.BinaryMarshaler = Command("")
	_ encoding.TextMarshaler   = Command("")
	_ encoding.BinaryMarshaler = TaskStatus("")
	_ encoding.TextMarshaler   = TaskStatus("")
)

// MarshalBinary encodes the command as its string.
func (c Command) MarshalBinary() ([]byte, error) { return []byte(string(c)), nil }

// MarshalText encodes the command as its string.
func (c Command) MarshalText() ([]byte, error) { return []byte(string(c)), nil }

// MarshalBinary encodes the status as its string.
func (s TaskStatus) MarshalBinary() ([]byte, error) { return []byte(string(s)), nil }

// MarshalText encodes the status as its string.
func (s TaskStatus) MarshalText() ([]byte, error) { return []byte(string(s)), nil }
