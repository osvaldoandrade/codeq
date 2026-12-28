package task

import (
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the rules of cancellation (ADR 0019).
//
// A task that waits ends CANCELLED at once. One that a worker holds is not
// taken away from it: the task keeps its lease and shows the request, and the
// worker, once it knows, decides. A result ends the task as the result says.
// Whatever else ends the delivery, a nack, a defer, an abandon or the end of the
// lease, ends the task CANCELLED, so nobody gets it again.

// Phases in which a cancel finds a task, the phase label of
// codeq_task_cancelled_total.
const (
	// PhaseWaiting: the task was ready or delayed.
	PhaseWaiting = "waiting"
	// PhaseInProgress: a worker held the task.
	PhaseInProgress = "in_progress"
)

// MaxCancelReason is the longest reason of a cancel, in bytes. The reason is a
// part of the stored task, which every heartbeat writes again, so it stays
// small.
const MaxCancelReason = 1024

// Cancel asks to cancel a task.
type Cancel struct {
	TaskID string
	// TenantID and Command are what the caller was allowed to cancel. A task
	// with this ID that has another of the two is an unknown task: the one the
	// caller asked about is gone, and somebody has used its ID again.
	TenantID string
	Command  domain.Command
	// Reason is why, in the words of the caller. It is the error of a task that
	// ends CANCELLED.
	Reason string
}

// Validate refuses a reason that is too long.
func (c Cancel) Validate() error {
	if len(c.Reason) > MaxCancelReason {
		return domain.ErrInvalidRequest.Withf("'reason' has %d bytes, over the limit of %d", len(c.Reason), MaxCancelReason)
	}
	return nil
}

// Names reports whether t is the task that c asks about.
func (c Cancel) Names(t *domain.Task) bool {
	return t.ID == c.TaskID && t.TenantID == c.TenantID && t.Command == c.Command
}

// Cancelled says what became of a Cancel that was accepted.
type Cancelled struct {
	// Task is the task as it is now: CANCELLED, or in progress with a cancel
	// request.
	Task *domain.Task
	// Ended reports that this Cancel ended the task. It is false for a task
	// that a worker holds, and for one that was cancelled before.
	Ended bool
	// CallbackStored is as in Returned.
	CallbackStored bool
}

// errDeadLettered refuses to cancel a task that has failed. The task waits for
// somebody to requeue it, so the caller may well want to get rid of it.
var errDeadLettered = domain.ErrTaskAlreadyFinished.Withf("this task has failed and is in the dead-letter queue; DELETE /v1/codeq/admin/tasks/{id} removes it")

// AlreadyFinished returns why t cannot be cancelled, or nil when it can or
// already is.
func AlreadyFinished(t *domain.Task) error {
	switch t.Status {
	case domain.StatusCompleted:
		return domain.ErrTaskAlreadyFinished
	case domain.StatusFailed:
		return errDeadLettered
	default:
		return nil
	}
}

// CancelRequested reports whether somebody has asked to cancel t, which a
// worker holds. Only a requeue from the dead-letter queue, which starts a new
// run, takes the request back.
func CancelRequested(t *domain.Task) bool { return t.CancelRequestedAt != nil }

// RequestCancel records on t, which a worker holds, that somebody has asked at
// the given time to cancel it.
func RequestCancel(t *domain.Task, reason string, at time.Time) {
	t.CancelRequestedAt, t.CancelReason = &at, reason
}

// ForgetCancel takes a cancel request off t, which starts a new run.
func ForgetCancel(t *domain.Task) { t.CancelRequestedAt, t.CancelReason = nil, "" }

// OutcomeMay reports why the holder of t may not finish it with status. Any
// worker may complete or fail its task. It may end the task CANCELLED only when
// somebody has asked for that: otherwise it would drop work that nobody has
// withdrawn.
func OutcomeMay(t *domain.Task, status domain.TaskStatus) error {
	if status == domain.StatusCancelled && !CancelRequested(t) {
		return domain.ErrCancelNotRequested
	}
	return nil
}

// CancelledResult is the result of a task that ends CANCELLED at the given time
// without one from its worker.
func CancelledResult(taskID, reason string, at time.Time) domain.ResultRecord {
	return domain.ResultRecord{TaskID: taskID, Status: domain.StatusCancelled, Error: reason, CompletedAt: at}
}

// SettledResult is the result that a worker submitted for t as it is stored: a
// CANCELLED one in which the worker says nothing of its own has the reason of
// the cancel as its error.
func SettledResult(t *domain.Task, result domain.ResultRecord) domain.ResultRecord {
	if result.Status == domain.StatusCancelled && result.Error == "" {
		result.Error = t.CancelReason
	}
	return result
}
