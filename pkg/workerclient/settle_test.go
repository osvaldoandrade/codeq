package workerclient

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// What a handler returned is delivered as soon as the server answers, and the lease of
// the task is kept until then.
func TestAResultSurvivesAnOutage(t *testing.T) {
	busy := domain.ErrLeaderUnavailable.Withf("no leader")
	busy.RetryAfter = time.Second
	unauthorized := &remote.SourceError{Err: domain.ErrUnauthorized}
	for name, err := range map[string]error{"unsent": errUnsent, "unclear": errUnclear, "no leader": busy, "no token": unauthorized, "a stranger": errors.New("404")} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				q.lease = 6 * time.Second
				q.refuse = fails("settle", err, 5*time.Minute)
				w := q.run(t, Config{}, takes(time.Second, Completed(map[string]int{"n": 1})))
				after(5*time.Minute + remote.LongestPause)
				if told := q.only(t); told.kind != resultCompleted || string(told.body) != `{"n":1}` || q.tasks["a"].Attempts != 1 {
					t.Errorf("the server was told %+v after %d deliveries", told, q.tasks["a"].Attempts)
				}
				if err := w.onlyEnd(t); err != nil {
					t.Errorf("OnSettled was told %v", err)
				}
			})
		})
	}
}

// The connection can break after the server has stored a result. The next try is then
// refused, and says that the first one was applied, as long as nobody else can have
// had the task.
func TestAnAnswerThatIsLost(t *testing.T) {
	for name, c := range map[string]struct {
		outage time.Duration // after the answer was lost
		want   []error
	}{
		"for a moment":          {0, []error{nil}},
		"longer than the lease": {time.Minute, []error{ErrLeaseLost, domain.ErrOutcomeUnknown, domain.ErrTaskNotInProgress}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				q.lease = 30 * time.Second
				q.lose = func(string, string) error { // the first renewal comes later
					q.lose, q.refuse = nil, fails("", errUnsent, c.outage)
					return errUnclear
				}
				w := q.run(t, Config{}, takes(time.Second, Nack(5, "again")))
				after(c.outage + 10*time.Second)
				q.only(t)
				err := w.onlyEnd(t)
				for _, want := range c.want {
					if !errors.Is(err, want) {
						t.Errorf("OnSettled was told %v, want %v", err, want)
					}
				}
			})
		})
	}
}

// The server removes a task at its deadline, whoever has the lease. What it answers then
// does not say whether the result was stored before.
func TestAnAnswerThatIsLostBeforeTheDeadline(t *testing.T) {
	for name, c := range map[string]struct {
		left    time.Duration // from the claim to the deadline
		refusal error         // of the tries after the outage
		unknown bool
	}{
		"it is far away":               {time.Hour, domain.ErrTaskNotFound, false},
		"it passes":                    {4 * time.Second, domain.ErrTaskNotFound, true},
		"it has passed for the server": {time.Hour, domain.ErrTaskExpired, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				q.left = c.left
				began := time.Now()
				q.refuse = func(op, _ string) error {
					switch since := time.Since(began); {
					case op != "settle":
						return nil
					case since < 2*time.Second:
						return errUnclear
					case since < 5*time.Second:
						return errUnsent
					}
					return c.refusal
				}
				w := q.run(t, Config{}, takes(time.Second, Completed(nil)))
				after(15 * time.Second) // the lease goes on for longer
				err := w.onlyEnd(t)
				if !c.unknown && err != nil || c.unknown && (!errors.Is(err, ErrLeaseLost) || !errors.Is(err, domain.ErrOutcomeUnknown) || !errors.Is(err, c.refusal)) {
					t.Errorf("OnSettled was told %v", err)
				}
			})
		})
	}
}

func TestAnEndingThatTheServerRefuses(t *testing.T) {
	cases := map[string]struct {
		returned Result
		refusal  error // of what the handler returned
		told     resultKind
		reason   string
	}{
		"a result that is too large": {Completed(map[string]int{"n": 1}), domain.ErrPayloadTooLarge, resultFailed, "the result was not stored: payload_too_large"},
		"one that is not accepted":   {FailedWith("no", map[string]int{"n": 1}), domain.ErrInvalidRequest, resultFailed, "no; the result was not stored: invalid_request"},
		"a cancel nobody asked for":  {Cancelled(), nil, resultNackedWithBackoff, "the handler returned Cancelled: cancel_not_requested"},
		"no permission":              {Completed(nil), domain.ErrForbidden, resultMissing, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				first := true
				q.refuse = func(op, _ string) error {
					if op != "settle" || !first {
						return nil
					}
					first = false
					return c.refusal
				}
				w := q.run(t, Config{}, takes(0, c.returned))
				after(time.Second)
				want := c.refusal
				if want == nil {
					want = domain.ErrCancelNotRequested
				}
				if err := w.onlyEnd(t); !errors.Is(err, want) {
					t.Errorf("OnSettled was told %v, want %v", err, want)
				}
				if c.told == resultMissing {
					if told := q.tellings(); len(told) != 0 {
						t.Errorf("the server was told %+v", told)
					}
					return
				}
				if told := q.only(t); told.kind != c.told || !strings.HasPrefix(told.reason, c.reason) || told.body != nil {
					t.Errorf("the server was told %+v, want %v with %q", told, c.told, c.reason)
				}
			})
		})
	}
}

// A server that fails for one task again and again must not hold a place for good.
func TestAServerThatFailsToStoreAResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.refuse = func(op, id string) error {
			if op == "settle" && id == "a" {
				return domain.ErrInternal.Withf("oops (request r-1)")
			}
			return nil
		}
		w := q.run(t, Config{LeaseSeconds: 60}, takes(0, Completed(nil)))
		if after(time.Minute); len(w.ends()) != 0 {
			t.Errorf("the client gave up after less than a lease: %v", w.ends())
		}
		after(2 * remote.LongestPause)
		ends := w.ends()
		if len(ends) != 2 || !errors.Is(ends[0].err, domain.ErrInternal) || ends[1].err != nil {
			t.Errorf("OnSettled was told %v", ends)
		}
		if w.logged("request r-1") != 1 {
			t.Errorf("the log does not say where to look:\n%s", w.log.String())
		}
	})
}
