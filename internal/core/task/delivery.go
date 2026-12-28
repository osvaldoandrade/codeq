package task

import (
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the rules of delivery accounting (ADR 0016).
//
// The attempts of a task are its deliveries: a claim adds one when it
// commits, and nothing else adds to them. A nack and an expired lease only
// compare them with the limit. A delivery that is given back unused is undone:
// it counts as a deferral instead, as long as the task has deferrals left.

// Limits are the bounds of the server for a task that sets none of its own.
type Limits struct {
	MaxAttempts  int
	MaxDeferrals int
}

// DefaultMaxDeferrals bounds the deferrals of a task when neither the task nor
// the server sets a limit. There is no way to ask for no bound.
const DefaultMaxDeferrals = 1000

// Why a task was dead-lettered. The reason is the error of the task when the
// worker gave no words of its own, and the reason label of
// codeq_task_completed_total always: what a worker says never becomes a label.
const (
	// ReasonMaxAttempts: the last delivery was nacked.
	ReasonMaxAttempts = "MAX_ATTEMPTS"
	// ReasonLeaseExpired: the lease of the last delivery ran out.
	ReasonLeaseExpired = "LEASE_EXPIRED"
	// ReasonMaxDeferrals: the task had no deferrals left, so giving it back
	// counted as a delivery, and it was the last one.
	ReasonMaxDeferrals = "MAX_DEFERRALS"
	// ReasonNotRetryable: a nack said that a retry is useless.
	ReasonNotRetryable = "NOT_RETRYABLE"
	// ReasonFailedResult: the worker submitted a result with the status
	// FAILED. The error of the task is the one of the result.
	ReasonFailedResult = "FAILED_RESULT"
)

// Nack says how a worker gives back a task whose run failed.
type Nack struct {
	// DelaySeconds is how long the task waits before it can be claimed
	// again. Zero means that it can be claimed at once.
	DelaySeconds int
	// Backoff leaves the delay to the server, which computes it from its
	// backoff policy and the attempts of the task. DelaySeconds must be zero.
	Backoff bool
	// NotRetryable dead-letters the task at once, whatever its attempts: the
	// worker knows that no delivery of it can succeed.
	NotRetryable bool
	// Reason is the error of the task if this nack dead-letters it.
	Reason string
}

// Deferral says how a task that was not run is given back.
type Deferral struct {
	// DelaySeconds is how long the task waits before it can be claimed
	// again. Zero means that it can be claimed at once.
	DelaySeconds int
	// Abandoned says that the worker gave up the task because it goes away.
	// It makes a difference to the attempt log only.
	Abandoned bool
	// Reason is what the worker said, for the attempt log.
	Reason string
}

// Outcome is how the delivery that is given back ends.
func (d Deferral) Outcome() domain.AttemptOutcome {
	if d.Abandoned {
		return domain.AttemptAbandoned
	}
	return domain.AttemptDeferred
}

// Extended says what a heartbeat gives the worker.
type Extended struct {
	// LeaseUntil is the end of the lease now, as the task shows it. It can come
	// before the time that was asked for, since no lease passes the deadline of
	// its task.
	LeaseUntil string
	// CancelRequested reports that somebody has asked to cancel the task, which
	// does not end the lease (ADR 0019).
	CancelRequested bool
}

// Returned says what became of a task that was given back.
type Returned struct {
	// Task is the task as it is stored now.
	Task *domain.Task
	// DelaySeconds is how long the task waits before it can be claimed again.
	DelaySeconds int
	// DeadLettered reports that this was the last delivery of the task: it
	// has failed and waits in the dead-letter queue.
	DeadLettered bool
	// Deferred reports that the delivery was undone: it counts as a deferral
	// and not as an attempt.
	Deferred bool
	// Cancelled reports that somebody had asked to cancel the task: it has
	// ended CANCELLED and does not go back (ADR 0019).
	Cancelled bool
	// CallbackStored reports that the task has ended and that its callback is
	// in the outbox (ADR 0026). When a task with a webhook has ended without
	// that, the caller sends the callback.
	CallbackStored bool
}

// Deferrals is how many deliveries of the task have been undone so far.
func (r Returned) Deferrals() int {
	if r.Task == nil {
		return 0
	}
	return r.Task.Deferrals
}

// Status names where the task is now: "requeued", "dlq" when it was dead-lettered,
// or "cancelled" when somebody had asked to cancel it and it has ended.
func (r Returned) Status() string {
	switch {
	case r.DeadLettered:
		return "dlq"
	case r.Cancelled:
		return "cancelled"
	default:
		return "requeued"
	}
}

// DeferStatus is the Status after a defer, or "deferred" when the delivery was
// undone.
func (r Returned) DeferStatus() string {
	if r.Deferred {
		return "deferred"
	}
	return r.Status()
}

// Submission is the result a worker submits for a task it holds. Finishing the
// task with it ends the delivery.
type Submission struct {
	WorkerID string
	TenantID string
	// Result names the task and is stored as it is.
	Result domain.ResultRecord
	// TraceParent and TraceState are the W3C trace context of the request, which
	// the callback of the task continues.
	TraceParent, TraceState string
}

// Finished is what became of a Submission: the task as it ended, or the reason
// that nothing happened to it.
type Finished struct {
	Task *domain.Task
	// CallbackStored is as in Returned.
	CallbackStored bool
	Err            error
}

// SubmitterMay reports why workerID may not finish t, a task of its tenant. The
// lease itself does not matter: as long as nobody has taken the task back, the
// work of its last holder is done and nobody else does it. No workerID stands for
// any other worker: an empty one holds nothing (ADR 0018 rule 2).
func SubmitterMay(t *domain.Task, workerID string) error {
	if t.Status != domain.StatusInProgress {
		return domain.ErrTaskNotInProgress
	}
	if t.WorkerID != "" && t.WorkerID != workerID {
		return domain.ErrNotLeaseOwner
	}
	return nil
}

// AttemptsSpent reports whether t has had its last delivery: one that fails
// now dead-letters it. A task is delivered at least once, whatever its limit
// says.
func AttemptsSpent(t *domain.Task, limits Limits) bool {
	return t.Attempts >= firstPositive(t.MaxAttempts, limits.MaxAttempts, 1)
}

// UndoDelivery takes back the delivery in hand of t, which was given back
// unused, and reports whether it did. A task without deferrals left stays as
// it is, and the delivery counts.
func UndoDelivery(t *domain.Task, limits Limits) bool {
	if t.Deferrals >= firstPositive(t.MaxDeferrals, limits.MaxDeferrals, DefaultMaxDeferrals) {
		return false
	}
	t.Attempts = max(t.Attempts-1, 0)
	t.Deferrals++
	return true
}

// LeaseText is how a task says when the lease of its worker ends: in UTC, and with a
// fraction of a second only when there is one. A text that was read into a time gives
// the same text again. A worker stream names the lease of a claim in this way, and
// SameDelivery compares the texts.
func LeaseText(until time.Time) string { return until.UTC().Format(time.RFC3339Nano) }

// SameDelivery reports whether stored, a task in progress, is still in the
// delivery that claimed shows: the task as its claim returned it. The worker is
// not enough to tell, because one worker ID can claim a task again after its
// lease ran out. A later delivery has other counters or, after a requeue from
// the dead-letter queue, at least a later lease. The counters cannot change
// while the task is held; a heartbeat moves the lease, and then somebody has
// received the task.
func SameDelivery(stored, claimed *domain.Task) bool {
	return stored.Attempts == claimed.Attempts && stored.Deferrals == claimed.Deferrals && stored.LeaseUntil == claimed.LeaseUntil
}

// firstPositive returns the first value above zero, or zero when there is
// none.
func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}
