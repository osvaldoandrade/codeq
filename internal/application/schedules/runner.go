package schedules

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	defaultTickInterval = time.Second
	fireTimeout         = 10 * time.Second

	outcomeEnqueued   = "enqueued"
	outcomeFailed     = "failed"
	outcomeSuperseded = "superseded"

	// oldCommandWarnEvery is how often the log repeats that one schedule fires
	// under a command new schedules may not have.
	oldCommandWarnEvery = time.Hour
	// maxLoggedCommand bounds the command in that line: a name stored before
	// the rule existed may have any length.
	maxLoggedCommand = 128
)

// TaskCreator enqueues the task of a slot. The scheduler service satisfies
// it; the slot's idempotency key makes a repeated call return the task the
// first call enqueued.
type TaskCreator interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
}

// Tasks is what the runner needs of the tasks its schedules create. The
// scheduler service satisfies it.
type Tasks interface {
	TaskCreator
	// GetTask fails with domain.ErrTaskNotFound for a task that is no longer
	// stored.
	GetTask(ctx context.Context, id string) (*domain.Task, error)
}

// createTask creates a task from the template of s. An empty key makes a new
// task on every call, and any other one makes a single task ever.
//
// The priority was checked when the schedule was stored. A topic that changed
// since must not keep a slot from ever being recorded, and a manual run makes
// the same task as a slot.
func createTask(ctx context.Context, tasks TaskCreator, s schedule.Schedule, key string, delaySeconds int) (*domain.Task, error) {
	return tasks.CreateTask(coretask.WithSingleUseKey(coretask.WithAcceptedPriority(ctx)), domain.Command(s.Spec.Command), s.Spec.TaskPayload(), s.Spec.Priority,
		s.Spec.Webhook, s.Spec.MaxAttempts, key, "", "", time.Time{}, delaySeconds, s.TenantID)
}

// RunnerOptions tunes the firing loop. Zero values select the defaults.
type RunnerOptions struct {
	// Interval between due scans, which begin when a full interval has passed;
	// default one second.
	Interval time.Duration
	// LeaderGate reports whether this node may fire. Nil means always (a
	// node without Raft is its own leader).
	LeaderGate func() bool
	// Upgraded reports whether every node of the cluster knows the fields
	// schedules gained in v0.7.0. Until it does the runner writes none of
	// them, so it keeps no history. Nil means always.
	Upgraded func() bool
	// Reasons reports whether every node of the cluster knows why a slot created
	// no task: schedule.OutcomeRefused and Run.Error, which are new in v0.8.0.
	// Until it does the history has such a slot as missed. Nil means always.
	Reasons func() bool
	Now     func() time.Time
	Logger  *slog.Logger
	// Draw returns a random number from 0 up to and without n, for the jitter
	// of a schedule. Nil means the random source of the process.
	Draw func(n int) int
}

// Runner fires due schedules. Each slot that fires enqueues exactly one task
// even across crashes and leader changes: the task is created under the slot's
// idempotency key before the slot is recorded, so a slot fired again (by
// this node after a failed Advance, by a new leader that never saw the
// Advance, or after a restore of a backup that was taken between the two)
// resolves to the task already enqueued, also when that one has run and is no
// longer stored.
type Runner struct {
	store    Store
	tasks    Tasks
	parse    schedule.Parser
	interval time.Duration
	leader   func() bool
	upgraded func() bool
	reasons  func() bool
	now      func() time.Time
	logger   *slog.Logger
	draw     func(n int) int
	// warned is when the log last named a schedule that fires under an old
	// command. Only the firing loop uses it, and nothing adds such schedules.
	warned map[string]time.Time
}

// NewRunner builds the firing loop; Start runs it.
func NewRunner(store Store, tasks Tasks, parse schedule.Parser, opts RunnerOptions) *Runner {
	r := &Runner{
		store: store, tasks: tasks, parse: parse, interval: opts.Interval, leader: opts.LeaderGate,
		upgraded: opts.Upgraded, reasons: opts.Reasons, now: opts.Now, logger: opts.Logger, draw: opts.Draw, warned: map[string]time.Time{},
	}
	if r.interval <= 0 {
		r.interval = defaultTickInterval
	}
	if r.leader == nil {
		r.leader = always
	}
	if r.upgraded == nil {
		r.upgraded = always
	}
	if r.reasons == nil {
		r.reasons = always
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	if r.draw == nil {
		r.draw = rand.IntN
	}
	return r
}

func always() bool { return true }

// Start runs the loop until ctx is done.
//
// wait returns when the loop has ended. Until then it may be in the middle of a
// slot, which reads the store and writes to it, so the store must stay open.
func (r *Runner) Start(ctx context.Context) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() {
		for {
			timer := time.NewTimer(untilNext(time.Now(), r.interval))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				r.tick(ctx)
			}
		}
	})
	return loop.Wait
}

// untilNext returns how long it is from now to the next full interval.
//
// A slot comes with a full second. A loop that looks at any other time finds two
// slots of "@every 1s" at once when it looks a moment too early for the first of
// them and a moment later than usual the next time, and most catch-up policies
// then give one up.
func untilNext(now time.Time, interval time.Duration) time.Duration {
	return now.Truncate(interval).Add(interval).Sub(now)
}

// tick settles every due slot. Errors are logged and retried on the next
// tick: a slot is recorded only after its task exists.
//
// Whether a slot fires is judged by the time of the scan, so a tick that takes
// long misses nothing of what it found. A schedule with several due slots
// settles one per round, so that its catch-up does not hold the others back.
func (r *Runner) tick(ctx context.Context) {
	if !r.leader() {
		return
	}
	now := r.now()
	due, err := r.store.Due(ctx, now)
	if err != nil {
		r.logger.Warn("schedule due scan failed", "err", err)
		return
	}
	for len(due) > 0 {
		var again []schedule.Schedule
		for _, s := range due {
			if ctx.Err() != nil || !r.leader() {
				return
			}
			if after, settled := r.fire(ctx, s, now); settled && after.DueAt(now) {
				again = append(again, after)
			}
		}
		due = again
	}
}

// fire takes one step of s, which is due at now: it settles the due slot and
// records it with the next one. It returns the schedule after the step, or
// false when the slot was not recorded. How the slots of an outage are settled
// is up to the catch-up policy (schedule.Decide).
func (r *Runner) fire(ctx context.Context, s schedule.Schedule, now time.Time) (schedule.Schedule, bool) {
	ctx, cancel := context.WithTimeout(ctx, fireTimeout)
	defer cancel()
	slot := s.NextRunAt
	rule, err := r.parse(s.Spec.Cron, s.Spec.Timezone)
	if err != nil {
		r.logger.Error("stored schedule no longer parses", "schedule", s.ScheduleID, "err", err)
		return s, false
	}
	decision := s.Decide(rule, now)
	step := schedule.Step{Version: s.Version, Slot: slot}
	var runs []schedule.Run
	if decision.Fires {
		run, err := r.settle(ctx, s)
		if err != nil {
			metrics.ScheduleFiresTotal.WithLabelValues(outcomeFailed).Inc()
			r.logger.Warn("schedule fire failed; retrying next tick", "schedule", s.ScheduleID, "slot", slot, "err", err)
			return s, false
		}
		runs = append(runs, run)
		// The default policy goes on after the time the task was created, not
		// after the scan, as it always has: a slot that came meanwhile does not
		// fire, so a schedule never creates two tasks at one time.
		if run.TaskID != "" && s.Spec.CatchUpPolicy() == schedule.CatchUpOne {
			decision = s.Decide(rule, run.FiredAt)
		}
		step.TaskID = run.TaskID
	}
	for _, missed := range decision.Missed {
		runs = append(runs, schedule.Run{Slot: missed, Outcome: schedule.OutcomeMissed})
	}
	step.Next, step.CatchUpRuns = decision.Next, decision.CatchUpRuns
	if r.upgraded() {
		step.Runs = r.recordable(runs)
	}
	after, applied, err := r.store.Advance(ctx, s.ScheduleID, step)
	if err != nil {
		r.logger.Warn("schedule advance failed; the slot replays to the same task", "schedule", s.ScheduleID, "slot", slot, "err", err)
		return s, false
	}
	if !applied {
		metrics.ScheduleFiresTotal.WithLabelValues(outcomeSuperseded).Inc()
		return s, false
	}
	count(runs)
	return after, true
}

// recordable returns runs as every node of the cluster can read them.
func (r *Runner) recordable(runs []schedule.Run) []schedule.Run {
	if r.reasons() {
		return runs
	}
	known := slices.Clone(runs)
	for i := range known {
		known[i].Error = ""
		if known[i].Outcome == schedule.OutcomeRefused {
			known[i].Outcome = schedule.OutcomeMissed
		}
	}
	return known
}

// settle creates the task of the due slot of s, unless the overlap policy holds
// the slot back, and returns the entry of the slot for the history. After an
// error the slot is tried again. One that has fired before keeps its task, which can
// be gone by now.
func (r *Runner) settle(ctx context.Context, s schedule.Schedule) (schedule.Run, error) {
	run := schedule.Run{Slot: s.NextRunAt, Outcome: schedule.OutcomeSkippedOverlap}
	if s.Spec.Overlap == schedule.OverlapSkip {
		if running, err := r.unfinished(ctx, s.LastTaskID); err != nil || running {
			return run, err
		}
	}
	delay := 0
	if s.Spec.JitterSeconds > 0 {
		delay = r.draw(s.Spec.JitterSeconds + 1)
	}
	task, err := createTask(ctx, r.tasks, s, schedule.SlotKey(s.ScheduleID, s.NextRunAt), delay)
	if spent := (*coretask.SpentKeyError)(nil); errors.As(err, &spent) {
		task, err = &domain.Task{ID: spent.TaskID}, nil
	}
	if err != nil {
		return r.giveUp(s, run, err)
	}
	r.warnOldCommand(s)
	run.Outcome, run.TaskID, run.FiredAt = schedule.OutcomeFired, task.ID, r.now().UTC()
	return run, nil
}

// giveUp returns the entry of a slot that gets no task because of err, or err
// itself for a slot to try again.
//
// A slot whose queue is full is missed, whatever the catch-up policy. As a
// failure it would be tried on every tick and fire as soon as a worker makes
// room, however late that is. A task that the server refuses for what it is, such
// as one without the expiresAt that its topic asks for, is refused on every tick,
// and only the log would say why the schedule does nothing.
func (r *Runner) giveUp(s schedule.Schedule, run schedule.Run, err error) (schedule.Run, error) {
	message, event := "", ""
	switch {
	case errors.Is(err, domain.ErrQueueFull):
		run.Outcome = schedule.OutcomeMissed
		message, event = "the queue of a schedule is full; the slot creates no task, see docs/limits.md", "codeq_schedule_slot_missed"
	case errors.Is(err, domain.ErrInvalidRequest):
		run.Outcome = schedule.OutcomeRefused
		message, event = "the task of a schedule was refused; the slot creates none, see docs/schedules.md", "codeq_schedule_slot_refused"
	default:
		return run, err
	}
	r.logger.Warn(message, "event", event, "schedule", s.ScheduleID, "slot", run.Slot, "err", err)
	run.Error = domain.AsError(err).Message
	return run, nil
}

// warnOldCommand tells the operator that a schedule fires under a command
// domain.ValidCommand refuses. The schedule was stored before the rule and
// keeps firing; only storing one is refused.
func (r *Runner) warnOldCommand(s schedule.Schedule) {
	command := s.Spec.Command
	if domain.ValidCommand(domain.Command(command)) {
		return
	}
	now := r.now()
	if last, named := r.warned[s.ScheduleID]; named && now.Sub(last) < oldCommandWarnEvery {
		return
	}
	r.warned[s.ScheduleID] = now
	r.logger.Warn("schedule fires under a command that new schedules may not have; store it again under another one, see docs/limits.md",
		"event", "codeq_schedule_old_command", "schedule", s.ScheduleID, "command", command[:min(len(command), maxLoggedCommand)])
}

// unfinished reports whether a task still waits or runs. One that is no longer
// stored does neither: its retention is over, or an administrator deleted it.
func (r *Runner) unfinished(ctx context.Context, taskID string) (bool, error) {
	if taskID == "" {
		return false, nil
	}
	task, err := r.tasks.GetTask(ctx, taskID)
	if errors.Is(err, domain.ErrTaskNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !task.Status.Finished(), nil
}

// count adds the runs of a recorded step to the metrics.
func count(runs []schedule.Run) {
	for _, run := range runs {
		outcome := string(run.Outcome)
		if run.Outcome == schedule.OutcomeFired {
			outcome = outcomeEnqueued
			metrics.ScheduleFireDelaySeconds.Observe(run.FiredAt.Sub(run.Slot).Seconds())
		}
		metrics.ScheduleFiresTotal.WithLabelValues(outcome).Inc()
	}
}
