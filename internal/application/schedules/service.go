package schedules

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// Store is the consumer-owned persistence boundary of the schedule catalog.
type Store interface {
	// Upsert creates the schedule, confirms an identical spec, or replaces
	// the spec. Replacing a spec with the same timing keeps the firing state.
	Upsert(ctx context.Context, desired schedule.Schedule) (current schedule.Schedule, created bool, err error)
	Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error)
	// Current is Get for a caller that writes by what it reads. Only the
	// leader answers it.
	Current(ctx context.Context, tenantID, name string) (schedule.Schedule, error)
	List(ctx context.Context, tenantID string) ([]schedule.Schedule, error)
	Delete(ctx context.Context, tenantID, name string) error
	// Due returns the schedules of every tenant whose next slot is at or
	// before now and that are not paused.
	Due(ctx context.Context, now time.Time) ([]schedule.Schedule, error)
	// Advance records what became of the due slot, with the next one, in one
	// write and returns the schedule after it. When the schedule is no longer
	// in the state the step was decided on, it writes nothing and reports
	// applied=false.
	Advance(ctx context.Context, scheduleID string, step schedule.Step) (after schedule.Schedule, applied bool, err error)
	// RecordRun adds a run outside the slots to the history.
	RecordRun(ctx context.Context, scheduleID string, run schedule.Run) error
}

// WebhookPolicy decides whether the server may call the webhook of a
// schedule. It returns a typed error for a destination the operator's
// outbound policy refuses. internal/webhookpolicy implements it.
type WebhookPolicy interface {
	Check(rawURL string) error
}

// Option sets an optional collaborator of the Service.
type Option func(*Service)

// WithWebhookPolicy makes Upsert refuse a schedule whose webhook the
// outbound policy does not allow. Without it only the URL shape is checked.
func WithWebhookPolicy(policy WebhookPolicy) Option {
	return func(s *Service) { s.webhooks = policy }
}

// Service coordinates validation and persistence without transport concerns.
type Service struct {
	store    Store
	parse    schedule.Parser
	now      func() time.Time
	webhooks WebhookPolicy
}

// NewService builds the schedule administration service.
func NewService(store Store, parse schedule.Parser, now func() time.Time, opts ...Option) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{store: store, parse: parse, now: now}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Upsert creates or reconciles a schedule idempotently. A webhook the
// outbound policy refuses fails with the policy's error before anything is
// stored: the schedule would create tasks whose callbacks could never be
// delivered.
func (s *Service) Upsert(ctx context.Context, tenantID, name string, spec schedule.Spec) (schedule.Schedule, bool, error) {
	desired, err := schedule.New(tenantID, name, spec, s.parse, s.now())
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	if s.webhooks != nil && desired.Spec.Webhook != "" {
		if err := s.webhooks.Check(desired.Spec.Webhook); err != nil {
			return schedule.Schedule{}, false, err
		}
	}
	return s.store.Upsert(ctx, desired)
}

// Get returns one schedule of the tenant.
func (s *Service) Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := schedule.ValidateIdentity(tenantID, name); err != nil {
		return schedule.Schedule{}, err
	}
	return s.store.Get(ctx, tenantID, name)
}

// List returns every schedule of the tenant, ordered by name.
func (s *Service) List(ctx context.Context, tenantID string) ([]schedule.Schedule, error) {
	if err := schedule.ValidateTenant(tenantID); err != nil {
		return nil, err
	}
	return s.store.List(ctx, tenantID)
}

// Delete removes a schedule idempotently.
func (s *Service) Delete(ctx context.Context, tenantID, name string) error {
	if err := schedule.ValidateIdentity(tenantID, name); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, name)
}
