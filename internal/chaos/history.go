package chaos

import (
	"encoding/json"
	"io"
	"sync"
	"time"
)

// Kind names what a client or the harness did.
type Kind string

// The operations a history records.
const (
	// KindCreate is a POST /tasks, or one create of a POST /tasks/batch.
	KindCreate Kind = "create"
	// KindClaim is a POST /tasks/claim.
	KindClaim Kind = "claim"
	// KindResult is a POST /tasks/{id}/result.
	KindResult Kind = "result"
	// KindNack is a POST /tasks/{id}/nack.
	KindNack Kind = "nack"
	// KindAbandon is a POST /tasks/{id}/abandon.
	KindAbandon Kind = "abandon"
	// KindHeartbeat is a POST /tasks/{id}/heartbeat.
	KindHeartbeat Kind = "heartbeat"
	// KindCancel is a POST /tasks/{id}/cancel.
	KindCancel Kind = "cancel"
	// KindSchedule is a read of a schedule the run created.
	KindSchedule Kind = "schedule"
	// KindPauseQueue is a POST /admin/queues/{command}/pause, and
	// KindResumeQueue one of /resume.
	KindPauseQueue  Kind = "pause-queue"
	KindResumeQueue Kind = "resume-queue"
	// KindCallback is a POST of the server to the webhook of a task, as the
	// receiver recorded it. The outcome is the answer of the receiver, and
	// Unknown when it has given none.
	KindCallback Kind = "callback"
	// KindPublish is a POST /topics/{topic}/publish.
	KindPublish Kind = "publish"
	// KindSubscribe is a PUT /admin/topics/{topic}/subscriptions/{name}, and
	// KindUnsubscribe the DELETE of it, which leaves the tasks that wait.
	KindSubscribe   Kind = "subscribe"
	KindUnsubscribe Kind = "unsubscribe"
	// KindFault is a change the nemesis made to the cluster.
	KindFault Kind = "fault"
	// KindOneLeader is a time in which Node led every shard, from Start to End. No
	// other node led one of them, and Node knew every pause that was answered
	// before.
	KindOneLeader Kind = "one-leader"
	// KindRefusal is an answer on a gRPC stream that refuses something, as it came over
	// the wire, and Refused says what. The clients of the streams hide most of them from
	// their user, because they try again.
	KindRefusal Kind = "refusal"
	// KindStream is a gRPC stream as a whole. It is only ever Refused.
	KindStream Kind = "stream"
)

// Outcome is what a client knows about an operation once it ended.
type Outcome string

// Only Ack is an acknowledgement. Unknown must never be read as "did not
// happen": the server may have applied the operation, or may still apply it.
const (
	// Ack is a 2xx answer.
	Ack Outcome = "ack"
	// Rejected is an answer the server derives from its state without
	// writing anything: not found, not the lease holder, not in progress, not
	// offered while the cluster has no ID.
	Rejected Outcome = "rejected"
	// NotWritten is a 503 leader_unavailable or a 429 storage_capacity. The
	// server says that it wrote nothing and never will, so the client may
	// send the operation again; the checker holds it to that (I9).
	NotWritten Outcome = "not-written"
	// Unknown is every other answer: another 5xx, a timeout, a connection
	// error.
	Unknown Outcome = "unknown"
)

// refused reports whether the server said that the operation changed nothing.
func (o Outcome) refused() bool { return o == Rejected || o == NotWritten }

// Again reports whether a client that wants the operation done sends it once
// more.
func (o Outcome) Again() bool { return o == NotWritten || o == Unknown }

// Task statuses, as the server spells them.
const (
	StatusPending    = "PENDING"
	StatusInProgress = "IN_PROGRESS"
	StatusCompleted  = "COMPLETED"
	StatusFailed     = "FAILED"
	StatusCancelled  = "CANCELLED"
)

// codeTaskNotFound is the error code of a 404 about a task.
const codeTaskNotFound = "task_not_found"

// featureUnavailable is the error code of a cluster that does not offer a request:
// one that has just been formed answers it to a backup and to a change of its
// members until it has its ID.
const featureUnavailable = "feature_unavailable"

// FaultFinalHeal is the fault the harness records once every fault is
// undone and no further one follows.
const FaultFinalHeal = "final-heal"

// Task is a task as a server returned it.
type Task struct {
	ID      string `json:"id"`
	Command string `json:"command"`
	// Logical is the key of the create that made the task. The workload
	// puts it in the payload, so every view of a task names its create.
	Logical     string    `json:"logical,omitempty"`
	Status      string    `json:"status"`
	WorkerID    string    `json:"workerId,omitempty"`
	LeaseUntil  string    `json:"leaseUntil,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	Deferrals   int       `json:"deferrals,omitempty"`
	MaxAttempts int       `json:"maxAttempts,omitempty"`
	DedupKey    string    `json:"deduplicationKey,omitempty"`
	Webhook     string    `json:"webhook,omitempty"`
	Location    string    `json:"lastKnownLocation,omitempty"`
	Error       string    `json:"error,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	// CancelRequestedAt and CancelReason are there once a cancel found the
	// task in the hands of a worker.
	CancelRequestedAt string `json:"cancelRequestedAt,omitempty"`
	CancelReason      string `json:"cancelReason,omitempty"`
	// ConcurrencyKey and ConcurrencyLimit are what the server knows of them.
	ConcurrencyKey   string `json:"concurrencyKey,omitempty"`
	ConcurrencyLimit int    `json:"concurrencyLimit,omitempty"`
	// Message is the key of the publish that made the task. The workload puts it
	// in the payload, as it does with Logical, so every task of a message names
	// its message whatever ID the server gave it.
	Message string `json:"message,omitempty"`
	// MessageID and Subscription are what the server says of the task of a
	// message: the ID of the message, and the subscription the task is for.
	MessageID    string `json:"messageId,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	// Recipients are the subscriptions the message was for, as the task records
	// them: the names of the tasks that were stored together with a comma between
	// them, and a bar between such groups. A claim returns the task without them.
	Recipients string `json:"recipients,omitempty"`
}

// same reports whether two views describe the same stored task.
func (t Task) same(o Task) bool {
	if !t.CreatedAt.Equal(o.CreatedAt) || !t.UpdatedAt.Equal(o.UpdatedAt) {
		return false
	}
	t.CreatedAt, t.UpdatedAt = o.CreatedAt, o.UpdatedAt
	return t == o
}

// claims is how often the task was claimed. A delivery that was given back
// unused is no attempt any more; it counts as a deferral.
func (t Task) claims() int { return t.Attempts + t.Deferrals }

// Result is a stored result as a server returned it.
type Result struct {
	Status string `json:"status"`
	// Token is the marker of whoever ended the task: the submitting worker put
	// it in the result body, or in the error of a result that is not COMPLETED,
	// and a client in the reason of its cancel.
	Token string `json:"token,omitempty"`
	Error string `json:"error,omitempty"`
}

// Event is what a callback says of the end of its task.
type Event struct {
	// ID and Attempt come from the headers.
	ID      string `json:"id,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	Type    string `json:"type,omitempty"`
	// Result is how the event says that the task ended.
	Result Result `json:"result"`
	// Digest stands for the body: two callbacks have the same one if every byte
	// is the same.
	Digest string `json:"digest"`
}

// Published is what the answer to a publish says of its message.
type Published struct {
	MessageID string `json:"messageId"`
	// Tasks are the tasks that the message has become. An error answer names
	// the message and no task.
	Tasks []Copy `json:"tasks,omitempty"`
}

// Copy names the task that a message has become for one subscription.
type Copy struct {
	Subscription string `json:"subscription"`
	ID           string `json:"id"`
}

// names returns the subscriptions that the answer names, in their order.
func (p *Published) names() []string {
	names := make([]string, len(p.Tasks))
	for i, task := range p.Tasks {
		names[i] = task.Subscription
	}
	return names
}

// ScheduleView is the firing state of a schedule at one read.
type ScheduleView struct {
	// LastRunAt is the slot fired last; zero before the first one.
	LastRunAt  time.Time `json:"lastRunAt"`
	LastTaskID string    `json:"lastTaskId,omitempty"`
	NextRunAt  time.Time `json:"nextRunAt"`
	// RecentRuns is the history the schedule keeps, the latest entry first.
	RecentRuns []SlotRun `json:"recentRuns,omitempty"`
}

// SlotRun is one entry of the history of a schedule. A slot that did not fire
// has no task.
type SlotRun struct {
	Slot    time.Time `json:"slot"`
	FiredAt time.Time `json:"firedAt,omitzero"`
	TaskID  string    `json:"taskId,omitempty"`
	Outcome string    `json:"outcome"`
}

// Op is one operation: who did what against which node, when, and what came
// back. Fields that do not apply to the operation's kind stay empty.
type Op struct {
	Seq    int    `json:"seq"`
	Kind   Kind   `json:"kind"`
	Client string `json:"client,omitempty"`
	Node   string `json:"node,omitempty"`
	// Start is taken before the request is sent and End after its answer,
	// or its failure, arrived.
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Outcome Outcome   `json:"outcome,omitempty"`
	Status  int       `json:"status,omitempty"`
	Error   string    `json:"error,omitempty"`
	// Refused is what a KindRefusal is about: KindClaim for a worker that is ready, for
	// example, and KindStream when the server ends the stream.
	Refused Kind `json:"refused,omitempty"`

	// Logical is the key of a create, or of the message of a publish; the
	// retries of one share it.
	Logical string `json:"logical,omitempty"`
	// Command is the command of a create, or the one that the schedule of a
	// read enqueues into. Every schedule of a run has a command of its own.
	Command string `json:"command,omitempty"`
	// TaskID is the ID a create chose, or the task any other operation acts
	// on.
	TaskID   string `json:"taskId,omitempty"`
	IdemKey  string `json:"idempotencyKey,omitempty"`
	DedupKey string `json:"deduplicationKey,omitempty"`
	// Batched says that the create came in a batch.
	Batched bool `json:"batched,omitempty"`

	// Worker is the identity the server knows the worker by.
	Worker       string `json:"worker,omitempty"`
	LeaseSeconds int    `json:"leaseSeconds,omitempty"`
	// Delivery names one acknowledged claim. A result, nack, abandon or
	// heartbeat carries the delivery it acts for.
	Delivery string `json:"delivery,omitempty"`

	// ResultStatus is COMPLETED, FAILED or CANCELLED. Token is unique per
	// submission and per cancel; the copies of one share it.
	ResultStatus string `json:"resultStatus,omitempty"`
	Token        string `json:"token,omitempty"`
	// CancelRequested is what the server told the worker with the answer to a
	// heartbeat: somebody has asked to cancel the task.
	CancelRequested bool `json:"cancelRequested,omitempty"`
	// LeaseUntil is when the lease ends after a heartbeat, if the server has said so
	// and the client has told the harness. Only the clients on a stream do.
	LeaseUntil time.Time `json:"leaseUntil,omitzero"`

	// Task is the task the server returned for a create, a claim or a cancel.
	Task *Task `json:"task,omitempty"`
	// Schedule is what the read of a schedule returned.
	Schedule *ScheduleView `json:"schedule,omitempty"`
	// PausedAt is when the pause began that the server returned for a pause.
	PausedAt *time.Time `json:"pausedAt,omitempty"`
	// Event is what a callback said.
	Event *Event `json:"event,omitempty"`
	// InDoubt marks a callback that was accepted while a backup was taken from which
	// the cluster was restored later (Loss.After). Nobody can say what the cluster
	// knows of it: that it has arrived, that it is owed, or not even that its task
	// had ended.
	InDoubt bool `json:"inDoubt,omitempty"`

	// Topic is the topic of a publish or of a change of a subscription, and
	// Subscription the name of the subscription that is changed.
	Topic        string `json:"topic,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	// MessageID is the ID a publish named. One that names none leaves the choice
	// to the server.
	MessageID string `json:"messageId,omitempty"`
	// Metadata is the metadata of the message of a publish, and Filter what a
	// subscription asks of it: it gets the messages that have all of these pairs.
	Metadata map[string]string `json:"metadata,omitempty"`
	Filter   map[string]string `json:"filter,omitempty"`
	// Published is what the answer to a publish said of the message: with a 2xx
	// the tasks it has become, and with an error at most its ID. It is nil when
	// the answer did not name the message.
	Published *Published `json:"published,omitempty"`

	// Fault names what the nemesis did and Target to what.
	Fault  string `json:"fault,omitempty"`
	Target string `json:"target,omitempty"`
	// ExpectProgress marks a fault that leaves a majority of nodes running
	// and connected: the cluster must accept a write again within the
	// recovery bound.
	ExpectProgress bool `json:"expectProgress,omitempty"`
}

// History is the append-only record of a run. It is safe for concurrent use.
type History struct {
	mu  sync.Mutex
	ops []Op
}

// Append records op as the next operation and returns its sequence number.
func (h *History) Append(op Op) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	op.Seq = len(h.ops) + 1
	h.ops = append(h.ops, op)
	return op.Seq
}

// Ops returns a copy of every operation recorded so far, in the order they
// ended.
func (h *History) Ops() []Op {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Op(nil), h.ops...)
}

// Len reports how many operations are recorded.
func (h *History) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ops)
}

// WriteJSONL writes ops to w, one JSON object per line.
func WriteJSONL(w io.Writer, ops []Op) error {
	enc := json.NewEncoder(w)
	for i := range ops {
		if err := enc.Encode(&ops[i]); err != nil {
			return err
		}
	}
	return nil
}
