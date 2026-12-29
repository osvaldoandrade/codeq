package workerclient

import (
	"context"
	"errors"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// transport is how a worker talks to the server: with a stream or with HTTP. Each of
// its methods is one try. Whether there is another one, and when, is for the run to
// decide, so that both behave in the same way.
type transport interface {
	// claim asks for the tasks of one place, and waits for them for as long as the
	// server holds such a request. It returns none when there were none. The run holds
	// them from the moment in which they came.
	//
	// When ctx ends it returns soon, and with it the tasks that the server had handed
	// out by then.
	claim(ctx context.Context) ([]*holding, error)
	// renew lets the lease of a task last for so many seconds from now on, or for the
	// default of the server when there are none.
	renew(ctx context.Context, taskID string, seconds int) (renewal, error)
	// report stores the progress of a task. asked is that of a renewal.
	report(ctx context.Context, taskID string, value []byte) (asked bool, err error)
	// settle tells the server what became of a task.
	settle(ctx context.Context, taskID string, o outcome) error
	// reason returns why somebody has asked to cancel a task, or nothing when that is
	// not known.
	reason(ctx context.Context, taskID string) string
	// close ends what the transport does by itself. The run calls nothing afterwards.
	close()
}

// delivery is a task that was handed out to the worker, and for how long.
type delivery struct {
	task  Task
	lease time.Duration
	clock clock
}

// deliveryOf returns a task that the server has handed out at claimed, with a lease until
// then. Both are zero when the server does not say so.
func deliveryOf(t Task, claimed, until time.Time) delivery {
	return delivery{task: t, lease: leaseFrom(claimed, until), clock: clock{there: claimed, here: time.Now()}}
}

// leaseFrom returns how long a lease lasts that began at claimed and ends at until.
func leaseFrom(claimed, until time.Time) time.Duration {
	if !claimed.IsZero() && until.After(claimed) {
		return until.Sub(claimed)
	}
	return defaultLease
}

// defaultLease is the length of a lease that nothing says.
const defaultLease = time.Minute

// clock is a moment on the clock of the server and on the one of this machine, which can
// differ. That of a claim is a little later here, because its answer had to come first.
type clock struct{ there, here time.Time }

// local returns a time of the server on the clock of this machine. Without a moment both
// clocks are taken for the same.
func (c clock) local(t time.Time) time.Time {
	if c.there.IsZero() {
		return t
	}
	return c.here.Add(t.Sub(c.there))
}

// renewal is what the server says when it extends a lease.
type renewal struct {
	// until is when the lease ends now, on the clock of the server. It is zero for a
	// server before v0.8.0 over HTTP, which does not say so.
	until time.Time
	// asked says that somebody has asked to cancel the task.
	asked bool
}

// refusedForGood reports whether the answer to a claim is the same next time, because
// the settings of the client or its token would have to change.
func refusedForGood(err error) bool {
	return isOneOf(err, domain.ErrUnauthorized, domain.ErrForbidden, domain.ErrEventTypeNotAllowed,
		domain.ErrInvalidRequest, domain.ErrRouteNotAllowed, domain.ErrBindingScopeDenied)
}

// lost reports whether err says that the task is not the worker's any more.
func lost(err error) bool {
	return isOneOf(err, domain.ErrTaskNotFound, domain.ErrTaskNotInProgress, domain.ErrNotLeaseOwner, domain.ErrTaskExpired)
}

func isOneOf(err error, codes ...error) bool {
	for _, code := range codes {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}
