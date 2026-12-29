package services

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// WithCancellation lets the scheduler cancel tasks while available returns nil.
// Otherwise a cancel fails with what it returns. Releases before v0.7.0 know
// neither the status CANCELLED nor a cancel request, and one of them that leads
// would drop the request and hand the task out again. So nothing is cancelled
// until every member of the cluster runs a later release. available is asked for
// every cancel. Without this option no task can be cancelled.
func WithCancellation(available func() error) SchedulerOption {
	return func(s *schedulerService) { s.cancellation = available }
}

// WithCancelNotice sets what is told of a task in progress that somebody has
// asked to cancel, once the request is stored, so that the worker can hear of it
// before its next heartbeat. notify must not block. It can be told of a task
// more than once.
func WithCancelNotice(notify func(task *domain.Task)) SchedulerOption {
	return func(s *schedulerService) { s.cancelNotice = notify }
}

// CancellationAvailable returns why no task can be cancelled now, or nil.
func (s *schedulerService) CancellationAvailable() error {
	if s.cancellation == nil {
		return domain.ErrFeatureUnavailable
	}
	return s.cancellation()
}

// TaskToCancel asks the leader of the task before it reads: a node that is
// behind would not find a task that its producer has just created.
func (s *schedulerService) TaskToCancel(ctx context.Context, id string) (*domain.Task, error) {
	if err := s.repo.RequireCurrentLeader(ctx, id); err != nil {
		return nil, err
	}
	return s.GetTask(ctx, id)
}

// CancelTask cancels a task. The producer of one that ended with it gets the
// result callback, unless the outbox has it; the worker of one in progress is
// told.
func (s *schedulerService) CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error) {
	if err := s.CancellationAvailable(); err != nil {
		return nil, err
	}
	if err := cancel.Validate(); err != nil {
		return nil, err
	}
	entry := audit.FromContext(ctx)
	entry.Text(audit.DetailCommand, string(cancel.Command))
	entry.Text(audit.DetailReason, cancel.Reason)
	cancelled, err := s.repo.CancelTask(ctx, cancel)
	if err != nil {
		return nil, expiredIsUnknown(err)
	}
	switch task := cancelled.Task; {
	case cancelled.Ended && !cancelled.CallbackStored:
		s.sendEndCallback(ctx, task)
	case task.Status == domain.StatusInProgress && s.cancelNotice != nil:
		// A repeated cancel tells the worker again: it may have come back on
		// another stream since.
		s.cancelNotice(task)
	}
	return cancelled.Task, nil
}
