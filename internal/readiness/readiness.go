// Package readiness decides whether this node can serve its role. The wiring
// registers one named check per condition (storage, Raft) and the HTTP layer
// reports the outcome on GET /readyz and GET /healthz. SetDraining makes the
// node unready whatever its checks say: it is the first thing that a node does
// when it is told to stop.
package readiness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultTimeout bounds one probe, and with it how long a check may take
// and still pass.
const DefaultTimeout = time.Second

// Statuses of a report and of the checks in it.
const (
	// StatusOK is a ready node and a check that passed.
	StatusOK = "ok"
	// StatusUnavailable is a node with a check that did not pass.
	StatusUnavailable = "unavailable"
	// StatusDraining is a node that is shutting down.
	StatusDraining = "draining"
	// StatusFailed is a check that returned an error.
	StatusFailed = "failed"
	// StatusTimeout is a check that did not return within the timeout.
	StatusTimeout = "timeout"
)

// Check is one named condition of readiness. Run returns nil while the
// condition holds. Its error is logged. Only a Public check has it sent to the
// caller of a probe, so any other may name what a public answer must not.
type Check struct {
	Name   string
	Run    func(ctx context.Context) error
	Public bool
}

// Result is the outcome of one check: ok, failed or timeout. Reason says why a
// Public check has failed.
type Result struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Report is the answer to a readiness probe. It names each check and its
// result, and why a Public one has failed. It holds no other data, so it is safe
// to serve unauthenticated.
type Report struct {
	// Status is ok, unavailable or draining.
	Status string   `json:"status"`
	Checks []Result `json:"checks,omitempty"`
}

// Ready reports whether the node can serve its role.
func (r Report) Ready() bool { return r.Status == StatusOK }

// PanicError is the failure of a check that panicked.
type PanicError struct {
	Value any
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("readiness check panicked: %v", e.Value)
}

// State is the readiness of one node: its checks and whether it is draining.
// It is safe for concurrent use.
type State struct {
	checks   []*guarded
	timeout  time.Duration
	draining atomic.Bool
}

// New returns the readiness of a node that is ready while every check
// passes. Without checks the node is ready until it drains.
func New(logger *slog.Logger, checks ...Check) *State {
	if logger == nil {
		logger = slog.Default()
	}
	state := &State{checks: make([]*guarded, len(checks)), timeout: DefaultTimeout}
	for i, check := range checks {
		state.checks[i] = &guarded{check: check, logger: logger}
	}
	return state
}

// SetDraining marks the node as shutting down (true) or serving (false).
// While it drains, every probe reports draining and no check runs.
func (s *State) SetDraining(draining bool) { s.draining.Store(draining) }

// Probe runs the checks side by side and reports the outcome within the
// timeout. A check that did not return within the timeout is reported as
// timeout, to the probe that started it and to every probe that joined it.
//
// A check runs at most once at a time: probes that arrive while it runs wait
// for that run. A check that hangs therefore holds one goroutine, however
// many probes ask, and each of them still answers within the timeout.
func (s *State) Probe(ctx context.Context) Report {
	if s.draining.Load() {
		return Report{Status: StatusDraining}
	}
	runs := make([]*run, len(s.checks))
	for i, check := range s.checks {
		runs[i] = check.join(s.timeout)
	}
	waiting, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	report := Report{Status: StatusOK, Checks: make([]Result, len(runs))}
	for i, r := range runs {
		select {
		case <-r.done:
		case <-waiting.Done():
		}
		result := Result{Name: s.checks[i].check.Name, Status: r.status()}
		if result.Status == StatusFailed { // so the run is over
			result.Reason = r.reason
		}
		if result.Status != StatusOK {
			report.Status = StatusUnavailable
		}
		report.Checks[i] = result
	}
	// Draining may have begun while the checks ran.
	if s.draining.Load() {
		return Report{Status: StatusDraining}
	}
	return report
}

// guarded is a check that runs at most once at a time and logs when its
// result changes.
type guarded struct {
	check  Check
	logger *slog.Logger

	mu sync.Mutex
	// running is the run in progress, shared by the probes that arrive
	// while it lasts.
	running *run
	// logged is the result of the check as last logged.
	logged string
}

// run is one execution of a check. result and reason are set before done is
// closed.
type run struct {
	done   chan struct{}
	result string
	// reason is why a Public check has failed.
	reason string
}

// status reports how the run stands now, without waiting for it.
func (r *run) status() string {
	select {
	case <-r.done:
		return r.result
	default:
		return StatusTimeout
	}
}

// join returns the run in progress and starts one when there is none.
func (g *guarded) join(timeout time.Duration) *run {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running == nil {
		g.running = &run{done: make(chan struct{})}
		go g.execute(g.running, timeout)
	}
	return g.running
}

// execute runs the check once. Its context is not a request's: the run
// outlives the probe that started it when others have joined.
//
// The run itself, not a probe, decides that the check is overdue. Probes
// join at different moments and give up at different moments, and all of
// them must be told the same about one run.
func (g *guarded) execute(r *run, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	overdue := time.AfterFunc(timeout, func() { g.note(StatusTimeout, nil, timeout) })
	err := runCheck(ctx, g.check)
	switch {
	case !overdue.Stop():
		// The check returned after the timeout. It has not passed,
		// whichever probe is still waiting for it.
		r.result = StatusTimeout
	case err != nil:
		r.result = StatusFailed
		if panicked := (*PanicError)(nil); g.check.Public && !errors.As(err, &panicked) {
			r.reason = err.Error()
		}
		g.note(StatusFailed, err, timeout)
	default:
		r.result = StatusOK
		g.note(StatusOK, nil, timeout)
	}
	g.mu.Lock()
	g.running = nil
	g.mu.Unlock()
	close(r.done)
}

// runCheck turns a panic into a failed check. A check runs outside the
// request goroutine, where no HTTP middleware would recover it.
func runCheck(ctx context.Context, check Check) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = &PanicError{Value: value}
		}
	}()
	return check.Run(ctx)
}

// note logs the result of a run when it differs from the one last logged:
// one line when the check stops passing and one when it passes again. A
// probe repeats every few seconds; the line does not.
func (g *guarded) note(result string, err error, timeout time.Duration) {
	g.mu.Lock()
	previous := g.logged
	g.logged = result
	g.mu.Unlock()
	if previous == result {
		return
	}
	switch {
	case result == StatusFailed:
		g.logger.Warn("readiness check failed", "check", g.check.Name, "err", err)
	case result == StatusTimeout:
		g.logger.Warn("readiness check timed out", "check", g.check.Name, "timeout", timeout.String())
	case previous != "":
		g.logger.Info("readiness check passes again", "check", g.check.Name)
	}
}
