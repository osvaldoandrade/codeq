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
	// renew extends the lease of a task from now on. asked says that somebody has
	// asked to cancel the task.
	renew(ctx context.Context, taskID string, seconds int) (asked bool, err error)
	// report stores the progress of a task. asked is that of renew.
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
	// deadline is that of the task, on the clock of this machine. It is zero for a task
	// without one.
	deadline time.Time
}

// deliveryOf returns a task that the server has handed out at claimed. Its clock can
// differ from the one of this machine.
func deliveryOf(t Task, claimed time.Time) delivery {
	d := delivery{task: t, lease: leaseOf(t.LeaseUntil, claimed)}
	switch {
	case t.ExpiresAt == nil:
	case claimed.IsZero():
		d.deadline = *t.ExpiresAt
	default:
		d.deadline = time.Now().Add(t.ExpiresAt.Sub(claimed))
	}
	return d
}

// defaultLease is the length of a lease that nothing says.
const defaultLease = time.Minute

// leaseOf returns how long a lease lasts that ends at until, an RFC 3339 time of the
// server, and began at from, on the same clock. Leases last whole seconds, and until has
// lost the rest of the one in which it ends.
func leaseOf(until string, from time.Time) time.Duration {
	end, err := time.Parse(time.RFC3339, until)
	if err != nil || from.IsZero() || !end.After(from) {
		return defaultLease
	}
	return (end.Sub(from) + time.Second - 1).Truncate(time.Second)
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
