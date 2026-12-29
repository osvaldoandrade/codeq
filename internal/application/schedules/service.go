package schedules

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// recordTimeout bounds the write that adds a manual run to the history. The
	// task exists by then, so it goes on when the client has left.
	recordTimeout = 5 * time.Second

	// comparedSlots is how many slots of a rule closestSlots compares.
	comparedSlots = 100
)

// comparedFrom is where closestSlots starts to count: the last hour of a
// Saturday, a month and a year. So the first slots cross into the next hour, day,
// week, month and year, where the slots of a rule can be closest.
var comparedFrom = time.Date(2022, time.December, 31, 22, 59, 59, 0, time.UTC)

// Store is the consumer-owned persistence boundary of the schedule catalog.
type Store interface {
	// Upsert creates the schedule, confirms an identical spec, or replaces
	// the spec. Replacing a spec with the same timing keeps the firing state.
	Upsert(ctx context.Context, desired schedule.Schedule) (current schedule.Schedule, created bool, err error)
	Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error)
	// Current is Get for a caller that writes by what it reads. Only the
	// leader answers it.
	Current(ctx context.Context, tenantID, name string) (schedule.Schedule, error)
	// List returns every schedule of a tenant, in the order of their names.
	List(ctx context.Context, tenantID string) ([]schedule.Schedule, error)
	// ListPage returns one page of them. A cursor that no page of this tenant
	// returned fails with domain.ErrInvalidCursor.
	ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error)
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

// QueuePolicy tells what the topic of a queue wants of its tasks (ADR 0020).
type QueuePolicy interface {
	// AllowsPriority reports whether a task may have the priority.
	AllowsPriority(ctx context.Context, cmd domain.Command, tenantID string, priority int) (bool, error)
	// RequiresExpiry reports whether a task has to say when it expires
	// (ADR 0012).
	RequiresExpiry(ctx context.Context, cmd domain.Command, tenantID string) (bool, error)
}

// Option sets an optional collaborator of the Service.
type Option func(*Service)

// WithQueuePolicy makes Upsert refuse a schedule whose tasks the topic of their
// queue does not allow. Only storing one is refused. When the topic changes later
// a stored schedule goes on with its priority, and the slots of one whose tasks
// need an expiry are refused in its history.
func WithQueuePolicy(policy QueuePolicy) Option {
	return func(s *Service) { s.queues = policy }
}

// WithWebhookPolicy makes Upsert refuse a schedule whose webhook the
// outbound policy does not allow. Without it only the URL shape is checked.
func WithWebhookPolicy(policy WebhookPolicy) Option {
	return func(s *Service) { s.webhooks = policy }
}

// WithTasks gives Run the scheduler that creates its task.
func WithTasks(tasks TaskCreator) Option {
	return func(s *Service) { s.tasks = tasks }
}

// WithLimits makes Upsert refuse a schedule that fires more often than the
// declared limits allow. Without it a schedule may fire as often as its rule
// says.
func WithLimits(l limits.Limits) Option {
	return func(s *Service) { s.limits = l }
}

// WithUpgraded tells the service when every node of the cluster knows the
// fields schedules gained in v0.7.0. While upgraded returns an error, which says
// what the cluster waits for, Upsert refuses a schedule that uses one and Run
// does not run. Without it they are always known.
func WithUpgraded(upgraded func() error) Option {
	return func(s *Service) { s.upgraded = upgraded }
}

// Service coordinates validation and persistence without transport concerns.
type Service struct {
	store    Store
	parse    schedule.Parser
	now      func() time.Time
	webhooks WebhookPolicy
	tasks    TaskCreator
	limits   limits.Limits
	upgraded func() error
	queues   QueuePolicy
}

// NewService builds the schedule administration service.
func NewService(store Store, parse schedule.Parser, now func() time.Time, opts ...Option) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{store: store, parse: parse, now: now, upgraded: func() error { return nil }}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Upsert creates or reconciles a schedule idempotently. It stores none whose
// tasks the server would refuse. A stored schedule can always be paused, whatever
// has changed since: see onlyPauses.
func (s *Service) Upsert(ctx context.Context, tenantID, name string, spec schedule.Spec) (schedule.Schedule, bool, error) {
	desired, err := schedule.New(tenantID, name, spec, s.parse, s.now())
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	if err := s.requireUpgraded(newerPart(name, desired.Spec)); err != nil {
		return schedule.Schedule{}, false, err
	}
	pauses, err := s.onlyPauses(ctx, desired)
	if err == nil && !pauses {
		err = s.checkTasks(ctx, desired)
	}
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	return s.store.Upsert(ctx, desired)
}

// onlyPauses reports whether desired is what is stored, except that it is paused. The
// limits, the outbound policy and the topic may have changed since it was stored. They
// are no reason to refuse this: a paused schedule creates no tasks.
func (s *Service) onlyPauses(ctx context.Context, desired schedule.Schedule) (bool, error) {
	if !desired.Spec.Paused {
		return false, nil
	}
	stored, err := s.store.Current(ctx, desired.TenantID, desired.Name)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	stored.Spec.Paused = true
	return schedule.SameSpec(stored.Spec, desired.Spec), err
}

// checkTasks refuses a schedule that fires too often, or whose tasks would be
// refused. A webhook that the outbound policy does not allow is among the reasons,
// because the callbacks could never be delivered.
func (s *Service) checkTasks(ctx context.Context, desired schedule.Schedule) error {
	if err := s.checkInterval(desired.Spec); err != nil {
		return err
	}
	if s.webhooks != nil && desired.Spec.Webhook != "" {
		if err := s.webhooks.Check(desired.Spec.Webhook); err != nil {
			return err
		}
	}
	return s.checkQueue(ctx, desired)
}

// checkInterval refuses a rule that fires more often than the server allows. It
// reads the rule in UTC, whatever the timezone of the schedule is: the hour that
// a change to summer time skips brings two slots closer once a year, and is no
// reason to refuse them.
func (s *Service) checkInterval(spec schedule.Spec) error {
	rule, err := s.parse(spec.Cron, "")
	if err != nil {
		return err
	}
	return s.limits.ScheduleInterval(closestSlots(rule))
}

// closestSlots returns the smallest distance between two slots of a rule, among
// comparedSlots of them. They are the same ones whenever it is called, so a rule
// is not accepted at one time of the day and refused at another. A rule that
// never fires has no two slots, and the distance is the longest there is.
func closestSlots(rule schedule.Expression) time.Duration {
	closest := time.Duration(math.MaxInt64)
	slot := rule.Next(comparedFrom)
	for i := 1; i < comparedSlots && !slot.IsZero(); i++ {
		next := rule.Next(slot)
		if !next.IsZero() {
			closest = min(closest, next.Sub(slot))
		}
		slot = next
	}
	return closest
}

// Run creates one task from the template of a schedule now, outside its slots:
// nothing of them changes, and a paused schedule runs as well. A run is a
// create, so the caller needs a grant for the command of the schedule; without
// one it fails with a CommandDeniedError. Every call creates a task.
func (s *Service) Run(ctx context.Context, tenantID, name string, grant schedule.CommandGrant) (*domain.Task, error) {
	if err := s.RunAvailable(); err != nil {
		return nil, err
	}
	if err := schedule.ValidateIdentity(tenantID, name); err != nil {
		return nil, err
	}
	sc, err := s.store.Current(ctx, tenantID, name)
	if err != nil {
		return nil, err
	}
	entry := audit.FromContext(ctx)
	entry.Text(audit.DetailCommand, sc.Spec.Command)
	if command := domain.Command(sc.Spec.Command); !grant.MayCreate(command) {
		return nil, &schedule.CommandDeniedError{Command: command}
	}
	task, err := createTask(ctx, s.tasks, sc, "", 0)
	if err != nil {
		return nil, err
	}
	entry.Text(audit.DetailTaskID, task.ID)
	metrics.ScheduleFiresTotal.WithLabelValues(string(schedule.OutcomeManual)).Inc()
	s.recordManual(ctx, sc.ScheduleID, task.ID)
	return task, nil
}

// recordManual adds a manual run to the history. The run has happened, so a
// failure here is not one of the request: answering it as "not the leader"
// would send the request to the new leader, which would create a second task.
func (s *Service) recordManual(ctx context.Context, scheduleID, taskID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	run := schedule.Run{FiredAt: s.now().UTC(), TaskID: taskID, Outcome: schedule.OutcomeManual}
	if err := s.store.RecordRun(ctx, scheduleID, run); err != nil {
		slog.WarnContext(ctx, "a manual run is missing from the history of its schedule", "schedule", scheduleID, "task", taskID, "err", err)
	}
}

// checkQueue refuses a schedule whose tasks the topic of its command does not
// allow.
func (s *Service) checkQueue(ctx context.Context, desired schedule.Schedule) error {
	if s.queues == nil {
		return nil
	}
	cmd := domain.Command(desired.Spec.Command)
	expires, err := s.queues.RequiresExpiry(ctx, cmd, desired.TenantID)
	if err != nil {
		return err
	}
	if expires {
		return &schedule.ValidationError{Field: "command", Message: "its topic has absoluteExpiry, and a schedule has no expiresAt for its tasks"}
	}
	allowed, err := s.queues.AllowsPriority(ctx, cmd, desired.TenantID, desired.Spec.Priority)
	if err == nil && !allowed {
		err = &schedule.ValidationError{Field: "priority", Message: "is not one of the priorityTiers of the topic of the command"}
	}
	return err
}

// Get returns one schedule of the tenant.
func (s *Service) Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := schedule.ValidateIdentity(tenantID, name); err != nil {
		return schedule.Schedule{}, err
	}
	return s.store.Get(ctx, tenantID, name)
}

// List returns every schedule of the tenant, ordered by name, without the
// histories: Get has the one of a schedule.
func (s *Service) List(ctx context.Context, tenantID string) ([]schedule.Schedule, error) {
	if err := schedule.ValidateTenant(tenantID); err != nil {
		return nil, err
	}
	all, err := s.store.List(ctx, tenantID)
	dropHistories(all)
	return all, err
}

// ListPage returns one page of what List returns. The limit is 0 for a page of the
// default size.
func (s *Service) ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	if err := schedule.ValidateTenant(tenantID); err != nil {
		return schedule.Page{}, err
	}
	size, err := paging.Size(limit)
	if err != nil {
		return schedule.Page{}, err
	}
	page, err := s.store.ListPage(ctx, tenantID, size, cursor)
	dropHistories(page.Schedules)
	return page, err
}

func dropHistories(listed []schedule.Schedule) {
	for i := range listed {
		listed[i].RecentRuns = nil
	}
}

// Delete removes a schedule idempotently.
func (s *Service) Delete(ctx context.Context, tenantID, name string) error {
	if err := schedule.ValidateIdentity(tenantID, name); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, name)
}
