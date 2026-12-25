// Package queues lets an administrator stop a queue, start it again and empty
// it (ADR 0020).
package queues

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// MaxReasonLength bounds, in characters, the reason somebody gives. Every
	// node keeps the reason of a pause in memory.
	MaxReasonLength = 500
	// DefaultPurgeLimit is how much one purge removes when the caller sets no
	// limit.
	DefaultPurgeLimit = 100
	// MaxPurgeLimit bounds one purge call. The storage commits in small chunks;
	// this caps how long the call runs.
	MaxPurgeLimit = 1000
)

var errReasonTooLong = domain.ErrInvalidRequest.Withf("'reason' is too long (use at most %d characters)", MaxReasonLength)

// States keeps which queues are paused.
type States interface {
	// Pause stores the pause of a queue. A queue that is paused already keeps
	// its first pause, which Pause returns with false.
	Pause(ctx context.Context, cmd domain.Command, tenantID string, pause domain.QueuePause) (stored domain.QueuePause, changed bool, err error)
	// Resume ends the pause of a queue and returns it. The pause is not Paused
	// when there was none.
	Resume(ctx context.Context, cmd domain.Command, tenantID string) (ended domain.QueuePause, err error)
}

// Tasks is what the service needs of the stored tasks.
type Tasks interface {
	// AwaitClaims waits for the claims that had a task in hand when it was
	// called.
	AwaitClaims(ctx context.Context) error
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error)
	PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error)
}

// Notifier tells the subscriptions of a queue that it has work.
type Notifier interface {
	NotifyQueueReady(ctx context.Context, cmd domain.Command, tenantID string)
}

// Service pauses, resumes and purges queues.
type Service struct {
	states    States
	tasks     Tasks
	notifier  Notifier
	available func() error
	logger    *slog.Logger
	now       func() time.Time
}

// NewService builds the service. available returns an error while some node of
// the cluster may not know the record that a pause writes. It is asked on every
// call, because the answer changes while a cluster is upgraded.
func NewService(states States, tasks Tasks, notifier Notifier, available func() error, logger *slog.Logger, now func() time.Time) *Service {
	return &Service{states: states, tasks: tasks, notifier: notifier, available: available, logger: logger, now: now}
}

// Available returns nil when the service can be used, and otherwise the error
// that every operation returns.
func (s *Service) Available() error { return s.available() }

// Pause stops the claims of a queue. by is who asks for it and reason why. No
// task of the queue is claimed after Pause has returned without an error, until
// somebody resumes it.
//
// To pause a paused queue changes nothing. It returns the first pause, with who
// asked for that one.
func (s *Service) Pause(ctx context.Context, cmd domain.Command, tenantID, by, reason string) (domain.QueuePause, error) {
	reason, err := s.check(ctx, reason)
	if err != nil {
		return domain.QueuePause{}, err
	}
	at := s.now().UTC()
	pause, changed, err := s.states.Pause(ctx, cmd, tenantID, domain.QueuePause{PausedAt: &at, PausedBy: by, PauseReason: reason})
	if err != nil {
		return domain.QueuePause{}, err
	}
	if changed {
		s.logger.InfoContext(ctx, "queue paused", "event", "codeq_queue_paused",
			"command", string(cmd), "tenant", tenantID, "by", by, "reason", reason)
	} else {
		audit.FromContext(ctx).Unchanged()
	}
	// Also for a pause that was there before: whoever asked for it may not have
	// waited to the end.
	if err := s.tasks.AwaitClaims(ctx); err != nil {
		return domain.QueuePause{}, err
	}
	return pause, nil
}

// Resume lets the claims of a queue go on and tells its subscriptions, which
// heard nothing during the pause, when tasks wait. To resume a queue that is not
// paused changes nothing.
func (s *Service) Resume(ctx context.Context, cmd domain.Command, tenantID, by, reason string) error {
	reason, err := s.check(ctx, reason)
	if err != nil {
		return err
	}
	ended, err := s.states.Resume(ctx, cmd, tenantID)
	if err != nil {
		return err
	}
	if !ended.Paused {
		audit.FromContext(ctx).Unchanged()
		return nil
	}
	s.logger.InfoContext(ctx, "queue resumed", "event", "codeq_queue_resumed",
		"command", string(cmd), "tenant", tenantID, "by", by, "reason", reason, "pausedAt", ended.PausedAt, "pausedBy", ended.PausedBy)
	// Whoever asked may have left, and a second call would find nothing to
	// resume and notify nobody.
	s.notifyWaiting(context.WithoutCancel(ctx), cmd, tenantID)
	return nil
}

// notifyWaiting tells the subscriptions of a queue about the tasks that wait
// there. A notification is a hint, so a failure goes to the log only.
func (s *Service) notifyWaiting(ctx context.Context, cmd domain.Command, tenantID string) {
	page, err := s.tasks.ListTasks(ctx, cmd, tenantID, domain.QueueStateReady, nil, 1, "")
	if err != nil {
		s.logger.WarnContext(ctx, "the subscriptions of a resumed queue were not notified", "event", "codeq_queue_resume_not_notified",
			"command", string(cmd), "tenant", tenantID, "error", err)
		return
	}
	if len(page.Tasks) > 0 {
		s.notifier.NotifyQueueReady(ctx, cmd, tenantID)
	}
}

// Purge deletes tasks that wait in one state of a queue: ready, delayed or
// dead-lettered. A task that a worker holds is never deleted. limit bounds one
// call, and 0 means DefaultPurgeLimit. A caller empties the state by repeating
// the call until nothing remains.
func (s *Service) Purge(ctx context.Context, cmd domain.Command, tenantID, by string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	if err := s.Available(); err != nil {
		return nil, err
	}
	if !state.Purgeable() {
		return nil, domain.ErrInvalidPurgeState
	}
	if limit == 0 {
		limit = DefaultPurgeLimit
	}
	if limit < 1 || limit > MaxPurgeLimit {
		return nil, domain.ErrInvalidPurgeLimit
	}
	entry := audit.FromContext(ctx)
	entry.Text(audit.DetailState, string(state))
	out, err := s.tasks.PurgeQueue(ctx, cmd, tenantID, state, limit)
	if err != nil {
		return nil, err
	}
	entry.Flag(audit.DetailRemaining, out.Remaining)
	if out.Purged > 0 {
		s.logger.InfoContext(ctx, "queue purged", "event", "codeq_queue_purged",
			"command", string(cmd), "tenant", tenantID, "by", by, "state", string(state), "purged", out.Purged, "remaining", out.Remaining)
	}
	return out, nil
}

// check refuses a request the service cannot serve. It notes the reason of the
// others for the audit trail and returns it without the space around it.
func (s *Service) check(ctx context.Context, reason string) (string, error) {
	if err := s.Available(); err != nil {
		return "", err
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > MaxReasonLength {
		return "", errReasonTooLong
	}
	audit.FromContext(ctx).Text(audit.DetailReason, reason)
	return reason, nil
}
