package workerclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

const (
	// earlyCancelFor is how long the client remembers the cancel of a task it
	// does not have. The server sends a cancel and the assignment of its task
	// from two places, so a cancel right after the claim can come first. Most
	// of the others are about a task the client has just settled, and must not
	// meet a new task under the same ID later.
	earlyCancelFor = 10 * time.Second
	// maxEarlyCancels bounds how many of them it remembers.
	maxEarlyCancels = 256

	// reportTimeout is how long ReportProgress tries.
	reportTimeout = 15 * time.Second
)

// holdings are the tasks that a run has got from the server and that are not settled
// yet. The zero value is ready to use.
type holdings struct {
	mu    sync.Mutex
	byID  map[string]*holding
	early map[string]earlyCancel // by task ID

	// empty, if set, is closed as soon as byID is empty.
	empty chan struct{}

	// busy counts what do has begun and is not done with. Nothing begins once the
	// holdings are closed.
	busy   sync.WaitGroup
	closed bool

	// spare are timers of tasks that are gone. Most tasks are done long before their
	// first renewal, and the next ones use their timers.
	spare []*renewer
	// deliveries counts the tasks that take has made known. A Task has its number.
	deliveries uint64
}

// renewer is the timer that renews the lease of one task at a time.
type renewer struct {
	timer *time.Timer
	of    atomic.Pointer[holding]
}

func (rn *renewer) fire() {
	if h := rn.of.Load(); h != nil {
		h.renew()
	}
}

// earlyCancel is the cancel of a task the client does not have.
type earlyCancel struct {
	reason string
	at     time.Time
}

func (c earlyCancel) old() bool { return time.Since(c.at) >= earlyCancelFor }

// take makes the tasks of a claim known. From now on a cancel finds them and their
// leases are renewed, also while they wait for a handler.
func (hs *holdings) take(r *run, got []delivery) []*holding {
	// They are one piece of memory, as they come and mostly go together.
	all, taken := make([]holding, len(got)), make([]*holding, len(got))
	for i := range got {
		h := &all[i]
		h.task = got[i].task
		h.begin(r, got[i].lease, got[i].clock)
		taken[i] = h
	}
	hs.keep(taken)
	return taken
}

// takeOff is take for the tasks that a stream has brought.
func (hs *holdings) takeOff(r *run, tasks []*workerv1.Task) []*holding {
	if len(tasks) == 0 {
		return nil
	}
	now := time.Now()
	all, taken := make([]holding, len(tasks)), make([]*holding, len(tasks))
	// The leases of tasks that were claimed together mostly end together, and the text
	// of that time is written once.
	var until time.Time
	var text string
	for i, p := range tasks {
		h := &all[i]
		h.task = taskOnStream(p)
		if end := timeOf(p.GetLeaseUntil()); end != until || i == 0 {
			until, text = end, leaseText(p)
		}
		h.task.LeaseUntil = text
		claimed := claimedOnStream(p)
		h.begin(r, leaseFrom(claimed, until), clock{there: claimed, here: now})
		taken[i] = h
	}
	hs.keep(taken)
	return taken
}

// keep is the part of take that needs the lock.
func (hs *holdings) keep(taken []*holding) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.byID == nil {
		hs.byID = make(map[string]*holding)
	}
	for _, h := range taken {
		id := h.task.ID
		if older := hs.byID[id]; older != nil {
			older.lose(errHandedOutAgain)
		}
		hs.deliveries++
		hs.byID[id], h.task.delivery = h, hs.deliveries
		if c, early := hs.early[id]; early {
			delete(hs.early, id)
			if !c.old() {
				h.cancel(c.reason)
			}
		}
		h.renewWith(hs.renewer())
	}
}

// of returns the holding of a task as a handler has got it, for its progress. When the
// worker does not hold that delivery any more, it returns one that nothing else knows:
// the server is asked all the same, and says what has become of the task.
func (hs *holdings) of(t *Task) *holding {
	hs.mu.Lock()
	h := hs.byID[t.ID]
	hs.mu.Unlock()
	if h != nil && h.task.delivery == t.delivery {
		return h
	}
	return &holding{run: t.run, task: *t, end: func(error) {}}
}

// renewer returns a timer for the renewals of a task: one that a task before has not
// needed any more, if there is one (locked).
func (hs *holdings) renewer() *renewer {
	n := len(hs.spare)
	if n == 0 {
		return &renewer{}
	}
	rn := hs.spare[n-1]
	hs.spare[n-1] = nil
	hs.spare = hs.spare[:n-1]
	return rn
}

// cancel tells the task with this ID that somebody has asked to cancel it.
func (hs *holdings) cancel(taskID, reason string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if h := hs.byID[taskID]; h != nil {
		h.cancel(reason)
		return
	}
	if hs.early == nil {
		hs.early = make(map[string]earlyCancel)
	}
	if len(hs.early) >= maxEarlyCancels {
		maps.DeleteFunc(hs.early, func(_ string, c earlyCancel) bool { return c.old() })
	}
	if len(hs.early) < maxEarlyCancels {
		hs.early[taskID] = earlyCancel{reason: reason, at: time.Now()}
	}
}

// forget is called when a task is not the worker's any more. rn is the timer of its
// renewals, if another task can have it.
func (hs *holdings) forget(h *holding, rn *renewer) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.byID[h.task.ID] == h {
		delete(hs.byID, h.task.ID)
	}
	if rn != nil && !hs.closed {
		hs.spare = append(hs.spare, rn)
	}
	hs.checkEmpty()
}

// none returns a channel that is closed as soon as the worker holds no task.
func (hs *holdings) none() <-chan struct{} {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	empty := make(chan struct{})
	hs.empty = empty
	hs.checkEmpty()
	return empty
}

// checkEmpty is called with the lock held.
func (hs *holdings) checkEmpty() {
	if hs.empty != nil && len(hs.byID) == 0 {
		close(hs.empty)
		hs.empty = nil
	}
}

// keptUntil reports whether the leases of all tasks last until then for sure.
func (hs *holdings) keptUntil(then time.Time) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for _, h := range hs.byID {
		if !h.lasts(then) {
			return false
		}
	}
	return true
}

// renewFor renews now, and once, the leases that do not last until then.
func (hs *holdings) renewFor(then time.Time) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	for _, h := range hs.byID {
		if !h.lasts(then) {
			h.renewNow()
		}
	}
}

// do calls f, unless the run is over.
func (hs *holdings) do(f func()) {
	hs.mu.Lock()
	if hs.closed {
		hs.mu.Unlock()
		return
	}
	hs.busy.Add(1)
	hs.mu.Unlock()
	defer hs.busy.Done()
	f()
}

// close waits for what do has begun, and lets nothing begin any more.
func (hs *holdings) close() {
	hs.mu.Lock()
	hs.closed = true
	hs.mu.Unlock()
	hs.busy.Wait()
}

// holding is one delivery of a task to the worker.
type holding struct {
	run  *run
	task Task
	// lease is how long the lease lasts from its beginning and, unless the server says
	// something else, from each renewal. It ends at the deadline at the latest, because
	// the server removes the task then. The deadline is zero for a task without one.
	lease    time.Duration
	deadline time.Time
	clock    clock

	// ctx is the context of the handler, and end ends it.
	ctx context.Context
	end context.CancelCauseFunc

	mu sync.Mutex
	// reporting has room for the one report that is under way. The server works on
	// several requests at a time, and an older value could be the one that stays. It is
	// made for the first report.
	reporting chan struct{}
	// renewal renews the lease. It is nil once there is no need for that.
	renewal *renewer
	pause   remote.Backoff
	// kept is a time until which the lease has not ended for sure, but for the deadline.
	kept      time.Time
	lost      error
	cancelled bool
}

var (
	errHandedOutAgain = errors.New("the server has handed the task out again")
	errOver           = errors.New("the client does not run any more")
)

// begin makes h the holding of the task that is in it, which was handed out at that
// moment with this lease.
func (h *holding) begin(r *run, lease time.Duration, at clock) {
	h.run, h.lease, h.clock = r, lease, at
	if h.task.ExpiresAt != nil {
		h.deadline = at.local(*h.task.ExpiresAt)
	}
	h.ctx, h.end = context.WithCancelCause(inTraceOf(r.handling, &h.task))
	h.task.run = r
	// The lease began before the answer came, but not long before.
	h.kept = at.here.Add(lease / 2)
}

// renewWith has rn renew the lease from now on.
func (h *holding) renewWith(rn *renewer) {
	h.mu.Lock() // the timer may be quicker than the assignment
	defer h.mu.Unlock()
	h.renewal = rn
	rn.of.Store(h)
	if rn.timer == nil {
		rn.timer = time.AfterFunc(h.interval(), rn.fire)
		return
	}
	rn.timer.Reset(h.interval())
}

// interval is the time between two renewals. Two of them can fail before the lease
// ends.
func (h *holding) interval() time.Duration { return h.lease / 3 }

// renew renews the lease, and does so again after a while.
func (h *holding) renew() {
	h.run.held.do(func() {
		began := time.Now()
		said, err := h.run.transport.renew(h.run.wire, h.task.ID, h.run.cfg.LeaseSeconds)
		h.renewed(began, said.until, err) // first, because the reason of a cancel can take a while
		if said.asked {
			h.askedToCancel()
		}
	})
}

// renewed takes note of the answer to a renewal that began at that time, and of when the
// lease ends now, if the server says so. Only the server says that a lease is lost: as
// long as it does not answer it does not give the task to anybody else either.
func (h *holding) renewed(began, until time.Time, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.renewal == nil {
		return
	}
	next := h.interval()
	switch {
	case err == nil:
		next = h.extended(began, until)
		h.pause.Reset()
	case lost(err):
		h.loseIt(err)
		return
	case errors.Is(err, domain.ErrForbidden):
		h.run.lacking.Do(func() {
			h.run.log.Error("workerclient: the leases cannot be renewed, so every handler has to end within its lease",
				"lease", h.lease, "err", err)
		})
		return
	default:
		_, atLeast := remote.Judge(err)
		next = max(min(h.pause.Next(atLeast), next), atLeast)
	}
	h.renewal.timer.Reset(next)
}

// extended takes note of the new end of the lease, and returns the time until the next
// renewal (locked). The lease began again when the server got the request, and the server
// can have granted less than the first time.
func (h *holding) extended(began, until time.Time) (next time.Duration) {
	h.kept, next = began.Add(h.lease), h.interval()
	if end := h.clock.local(until); !until.IsZero() && end.Before(h.kept) {
		h.kept = end
		// No renewal gets past the deadline.
		if h.deadline.IsZero() || end.Before(h.deadline) {
			next = min(next, max(end.Sub(began)/3, time.Second))
		}
	}
	return next
}

// renewNow renews the lease before it is time for that.
func (h *holding) renewNow() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.renewal != nil {
		h.renewal.timer.Reset(0)
	}
}

// release ends the renewals. The task is settled, or lost, or left to its lease.
func (h *holding) release() {
	h.mu.Lock()
	rn := h.stopRenewing()
	h.mu.Unlock()
	h.end(nil)
	h.run.held.forget(h, rn)
}

// stopRenewing returns the timer of the renewals when it can serve another task: one
// that has not come to its time does nothing more for this task.
func (h *holding) stopRenewing() *renewer {
	rn := h.renewal
	if rn == nil {
		return nil
	}
	h.renewal = nil
	pending := rn.timer.Stop()
	rn.of.Store(nil)
	if !pending {
		return nil
	}
	return rn
}

// lose notes that the task is not the worker's any more, and tells its handler.
func (h *holding) lose(why error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loseIt(why)
}

func (h *holding) loseIt(why error) {
	h.stopRenewing()
	if h.lost == nil {
		h.lost = fmt.Errorf("%w: %w", ErrLeaseLost, why)
		h.end(h.lost)
	}
}

// isLost returns why the task is not the worker's any more, and nil while it is.
func (h *holding) isLost() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lost
}

// isKept reports whether the lease has not ended for sure.
func (h *holding) isKept() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isKeptAt(time.Now())
}

// isKeptAt is isKept for that time (locked).
func (h *holding) isKeptAt(when time.Time) bool {
	return when.Before(h.kept) && (h.deadline.IsZero() || when.Before(h.deadline))
}

// lasts reports whether the lease lasts until then for sure. A task that is lost has none
// that anybody could wait for.
func (h *holding) lasts(then time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lost != nil || h.isKeptAt(then)
}

// askedToCancel is cancel for an answer that does not have the reason.
func (h *holding) askedToCancel() {
	if !h.isCancelled() {
		h.cancel(h.run.transport.reason(h.run.wire, h.task.ID))
	}
}

// cancel tells the handler that somebody has asked to cancel the task.
func (h *holding) cancel(reason string) {
	h.mu.Lock()
	h.cancelled = true
	h.mu.Unlock()
	cause := ErrCancelRequested
	if reason != "" {
		cause = fmt.Errorf("%w: %s", ErrCancelRequested, reason)
	}
	h.end(cause)
}

func (h *holding) isCancelled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelled
}

// report is Task.ReportProgress.
func (h *holding) report(ctx context.Context, value []byte) error {
	err := errOver
	h.run.held.do(func() {
		ctx, cancel := context.WithTimeout(ctx, reportTimeout)
		defer cancel()
		defer context.AfterFunc(h.run.wire, cancel)()
		reporting := h.turn()
		select {
		case reporting <- struct{}{}:
			defer func() { <-reporting }()
			err = h.tryToReport(ctx, value)
		case <-ctx.Done():
			err = remote.Ended(ctx)
		}
	})
	return err
}

// turn returns reporting.
func (h *holding) turn() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reporting == nil {
		h.reporting = make(chan struct{}, 1)
	}
	return h.reporting
}

func (h *holding) tryToReport(ctx context.Context, value []byte) error {
	var pause remote.Backoff
	for {
		asked, err := h.run.transport.report(ctx, h.task.ID, value)
		if asked {
			h.askedToCancel()
		}
		verdict, atLeast := remote.Judge(err)
		switch {
		case err == nil:
			return nil
		case lost(err):
			h.lose(err)
			return h.isLost()
		case verdict == remote.Refused, !pause.Wait(ctx, atLeast):
			return err
		}
	}
}

// attrs returns what the log says about the task, with err and more pairs.
func (h *holding) attrs(err error, more ...any) []any {
	return append([]any{"taskId", h.task.ID, "command", h.task.Command, "err", err}, more...)
}
