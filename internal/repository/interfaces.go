package repository

import (
	"context"
	"encoding/json"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// LeaderGate comes before a read that decides a write.
type LeaderGate interface {
	// RequireCurrentLeader returns nil once this node leads the Raft group
	// that holds taskID and has applied everything the earlier leaders of the
	// group committed. A node that does not lead gets an error that satisfies
	// domain.LeaderHint. Without Raft it always returns nil.
	//
	// A caller that reads a task to decide whether to change it calls this
	// first: right after an election the store of the new leader may still
	// miss writes its predecessor acknowledged. Repository methods that read
	// and write in one call do it themselves.
	RequireCurrentLeader(ctx context.Context, taskID string) error
}

// TaskRepository is the queue storage contract. The server implements it
// with Pebble. Callers depend on this interface, not on a backend.
type TaskRepository interface {
	LeaderGate
	Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error)
	// EnqueueWithReady behaves like Enqueue but also reports whether this insert just
	// transitioned the immediate pending queue from empty to non-empty.
	EnqueueWithReady(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error)
	// EnqueueMany is EnqueueWithReady for the creates of a batch, whose tasks are
	// written together. Each create has the outcome that it would have if it came
	// alone after the ones before it. It looks at RunAt and not at DelaySeconds.
	EnqueueMany(creates []coretask.Create) []coretask.Created
	// Claim leases a task to workerID. The task comes back without its attempt
	// log, which is for those who follow the task and not for its worker.
	Claim(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, inspectLimit int, maxAttemptsDefault int, tenantID string) (*domain.Task, bool, error)
	// ClaimWaiter lets a claim wait for the queues of (commands, tenantID)
	// when it finds nothing in them. The caller closes it.
	ClaimWaiter(commands []domain.Command, tenantID string) ClaimWaiter
	// Heartbeat, Progress, Nack and Defer are the lease-holder operations.
	// A lease belongs to a worker inside a tenant (ADR 0018 rule 2): a task
	// that is not of tenantID fails with domain.ErrTaskNotFound, exactly as
	// an unknown task does, before anything else about it is examined. A
	// task nobody holds then fails with domain.ErrTaskNotInProgress, and one
	// that another worker holds with domain.ErrNotLeaseOwner.
	//
	// Heartbeat and Progress tell the worker whether somebody has asked to
	// cancel its task. The other two end such a task CANCELLED (ADR 0019).
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error)
	// Progress stores the progress value reported by the worker holding the
	// lease of an in-progress task.
	Progress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error)
	// Nack gives back a task whose run failed. The task waits for its next
	// delivery or, when this was the last one, is dead-lettered.
	Nack(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack, limits coretask.Limits) (coretask.Returned, error)
	// Defer gives back a task the worker did not run. The delivery is undone
	// and counts as a deferral; once the task has used up its deferrals, a
	// Defer is a Nack.
	Defer(ctx context.Context, taskID, workerID, tenantID string, deferral coretask.Deferral, limits coretask.Limits) (coretask.Returned, error)
	// Release is Defer, without a delay, for a claim that did not reach its
	// worker. claimed is the task as the claim returned it. When that delivery
	// has ended meanwhile it changes nothing and fails like the lease-holder
	// operations.
	Release(ctx context.Context, claimed *domain.Task, limits coretask.Limits) (coretask.Returned, error)
	MoveDueDelayed(ctx context.Context, cmd domain.Command, limit int) (int, error)
	PendingLength(ctx context.Context, cmd domain.Command) (int64, error)
	// Get fails with domain.ErrTaskNotFound, or with domain.ErrTaskExpired
	// for a task that is stored and past its deadline.
	Get(ctx context.Context, taskID string) (*domain.Task, error)
	// AdminQueues counts the queue entries of one tenant, by command and
	// queue, and names its paused queues. It counts no entry of another tenant.
	AdminQueues(ctx context.Context, tenantID string) (map[string]any, error)
	// AdminQueuesAllTenants does the same for every tenant. It is
	// the one listing that crosses tenants, so only the view of an operator
	// may ask for it (ADR 0018 rule 4).
	AdminQueuesAllTenants(ctx context.Context) (map[string]any, error)
	QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error)
	// ListQueues returns the queues that have a task or are paused, in the order
	// of their tenants and then of their commands: up to query.Limit of them,
	// resuming after query.Cursor. It lists no queue of another tenant, unless
	// query asks for all tenants, and what AdminQueuesAllTenants says about that
	// holds here too. It fails with domain.ErrInvalidCursor.
	ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error)
	// ListTasks returns up to limit tasks of one (cmd, tenant) queue state,
	// resuming after cursor (empty for the first page). See ADR 0005. It lists
	// the tasks that carry every entry of metadata, or every task when metadata
	// is empty. A filtered call reads a bounded number of tasks, and one for
	// finished tasks a bounded number of entries, so its page may be short, or
	// empty, and still have a cursor.
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error)
	// CleanupFinished removes up to limit finished tasks of one tenant whose
	// retention ended at or before the given time, with their results. It
	// leaves every other task, and every retention entry of another tenant, in
	// place. The sweep across tenants belongs to the background reaper and is
	// not part of this contract.
	CleanupFinished(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
	// RequeueDLQTask moves one dead-lettered task back to the ready queue
	// of its priority with no attempts and no error. It fails with
	// domain.ErrTaskNotFound or domain.ErrTaskNotInDLQ. See ADR 0009.
	RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error)
	// RequeueDLQ requeues up to limit tasks of the (cmd, tenant) dead-letter
	// queue and reports whether entries remain. limit 0 only reports.
	RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	// DeleteTask removes a task that is not in progress, its result and the
	// queue index entry that points at it. It fails with
	// domain.ErrTaskNotFound or domain.ErrTaskInProgress. See ADR 0009 for
	// what it leaves behind.
	DeleteTask(ctx context.Context, taskID string) error
	// PurgeQueue deletes tasks that wait in one state of the (cmd, tenant)
	// queue, ready, delayed or dlq, and reports whether entries remain. limit
	// bounds the queue entries one call removes, and 0 only reports. A task
	// that a claim has in hand stays, and so does every task in progress.
	PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error)
	// AwaitClaims returns once every claim that had a task in hand when it was
	// called has committed or given the task back. Claims see at once that a
	// queue is paused, so after it no lease of a paused queue begins.
	AwaitClaims(ctx context.Context) error
	// CancelTask cancels the task that c names: one that waits ends CANCELLED
	// at once, and one that a worker holds shows the request and ends as the
	// worker settles it. It fails with domain.ErrTaskNotFound or
	// domain.ErrTaskAlreadyFinished; repeating a cancel changes nothing. See
	// ADR 0019.
	CancelTask(ctx context.Context, c coretask.Cancel) (coretask.Cancelled, error)
}

// ResultRepository stores task results and the completion transition. A
// missing task is domain.ErrTaskNotFound; a task without a result has the
// code of domain.ErrNotFound.
type ResultRepository interface {
	LeaderGate
	GetTask(ctx context.Context, id string) (*domain.Task, error)
	GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error)
	GetResult(ctx context.Context, id string) (*domain.ResultRecord, error)
	// Finish ends a task with the result of the worker that holds it. The
	// result, the task and its queue entries change in one commit, so a result
	// is stored exactly when its task is finished. It fails like the
	// lease-holder operations of TaskRepository, and accepts the holder of a
	// lease that has run out until the task is taken back.
	Finish(ctx context.Context, submission coretask.Submission) (*domain.Task, error)
	// FinishMany is Finish for several tasks. It answers every submission, in
	// order: one that fails changes nothing and does not keep the others. Of
	// two submissions for one task the first counts.
	FinishMany(ctx context.Context, submissions []coretask.Submission) []coretask.Finished
	DecodeBase64(s string) ([]byte, error)
}

// SubscriptionRepository stores worker subscriptions for queue-ready
// notifications. A subscription belongs to the tenant of the token that
// created it (ADR 0018): every lookup made for a task names that task's
// tenant and sees only subscriptions of that tenant. A subscription stored
// without a tenant matches no task and no caller.
type SubscriptionRepository interface {
	Create(ctx context.Context, sub domain.Subscription, ttlSeconds int) (*domain.Subscription, error)
	// Heartbeat extends a subscription of tenantID. A subscription of
	// another tenant fails with the code of domain.ErrNotFound, as an
	// unknown one does.
	Heartbeat(ctx context.Context, id, tenantID string, ttlSeconds int) (*domain.Subscription, error)
	Get(ctx context.Context, id string) (*domain.Subscription, error)
	// ListActive returns the unexpired subscriptions of tenantID for cmd.
	ListActive(ctx context.Context, cmd domain.Command, tenantID string, now time.Time) ([]domain.Subscription, error)
	// HasActive reports, without reading storage, whether tenantID may have
	// a subscription for cmd. False is definitive for the caller; true
	// means ListActive decides.
	HasActive(ctx context.Context, cmd domain.Command, tenantID string) bool
	AllowNotify(ctx context.Context, id string, minIntervalSeconds int) (bool, error)
	AllowNotifyBatch(ctx context.Context, subs []domain.Subscription) (map[string]bool, error)
	// NextGroupIndex rotates over the mod members of a delivery group. A
	// group ID is a name inside its tenant.
	NextGroupIndex(ctx context.Context, cmd domain.Command, tenantID, groupID string, mod int) (int, error)
	CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error)
}
