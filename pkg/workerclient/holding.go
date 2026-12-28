package workerclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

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
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.byID == nil {
		hs.byID = make(map[string]*holding)
	}
	taken := make([]*holding, len(got))
	for i, d := range got {
		h := newHolding(r, d)
		if older := hs.byID[d.task.ID]; older != nil {
			older.lose(errHandedOutAgain)
		}
		hs.byID[d.task.ID] = h
		if c, early := hs.early[d.task.ID]; early {
			delete(hs.early, d.task.ID)
			if !c.old() {
				h.cancel(c.reason)
			}
		}
		taken[i] = h
	}
	return taken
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

func (hs *holdings) forget(h *holding) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.byID[h.task.ID] == h {
		delete(hs.byID, h.task.ID)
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
	// reporting has room for the one report that is under way. The server works on
	// several requests at a time, and an older value could be the one that stays.
	reporting chan struct{}

	mu sync.Mutex
	// renewal renews the lease. It is nil once there is no need for that.
	renewal *time.Timer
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

func newHolding(r *run, d delivery) *holding {
	h := &holding{run: r, task: d.task, lease: d.lease, clock: d.clock, reporting: make(chan struct{}, 1)}
	if d.task.ExpiresAt != nil {
		h.deadline = d.clock.local(*d.task.ExpiresAt)
	}
	h.ctx, h.end = context.WithCancelCause(inTraceOf(r.handling, d.task))
	h.task.report = h.report
	// The lease began before the answer came, but not long before.
	h.kept = time.Now().Add(d.lease / 2)
	h.mu.Lock() // the timer may be quicker than the assignment
	defer h.mu.Unlock()
	h.renewal = time.AfterFunc(h.interval(), h.renew)
	return h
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
	h.renewal.Reset(next)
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
		h.renewal.Reset(0)
	}
}

// release ends the renewals. The task is settled, or lost, or left to its lease.
func (h *holding) release() {
	h.mu.Lock()
	h.stopRenewing()
	h.mu.Unlock()
	h.end(nil)
	h.run.held.forget(h)
}

func (h *holding) stopRenewing() {
	if h.renewal != nil {
		h.renewal.Stop()
		h.renewal = nil
	}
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
		select {
		case h.reporting <- struct{}{}:
			defer func() { <-h.reporting }()
			err = h.tryToReport(ctx, value)
		case <-ctx.Done():
			err = remote.Ended(ctx)
		}
	})
	return err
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
