package workerclient

import (
	"cmp"
	"errors"
	"fmt"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// settle tells the server what became of a task, as often as it takes to get an
// answer. The error says why the task has not ended as o says.
func (r *run) settle(h *holding, o outcome) error {
	began := time.Now()
	return r.settled(h, o, began, r.transport.settle(r.wire, h.task.ID, o))
}

// settled is settle after a first try, which began at that time and was answered so.
func (r *run) settled(h *holding, o outcome, began time.Time, answer error) error {
	if answer == nil {
		return nil
	}
	s := settling{run: r, of: h, tell: o, began: began}
	for {
		if done, err := s.next(answer); done {
			return err
		}
		answer = r.transport.settle(r.wire, h.task.ID, s.tell)
	}
}

// settling is what settle remembers.
type settling struct {
	run   *run
	of    *holding
	tell  outcome
	began time.Time
	pause remote.Backoff
	// refused is why the server is told something else by now.
	refused error
	// unclear says that an earlier try may have been applied.
	unclear bool
}

// next decides what follows on the answer to a try. It returns when the server is to
// be told again, or with done when there is nothing left to do.
func (s *settling) next(answer error) (done bool, err error) {
	verdict, atLeast := remote.Judge(answer)
	instead, other := s.tell.instead(answer)
	switch {
	case answer == nil:
		return true, s.refused
	case lost(answer):
		return true, s.lost(fmt.Errorf("%w: %w", ErrLeaseLost, answer))
	case other:
		s.tell, s.refused = instead, cmp.Or(s.refused, answer)
		return false, nil
	case isRefusal(verdict, answer), s.isHopeless(answer):
		return true, answer
	}
	s.unclear = s.unclear || verdict == remote.Unclear
	if !s.pause.Wait(s.run.wire, atLeast) {
		return true, fmt.Errorf("the worker stopped before the server had answered: %w", answer)
	}
	if err := s.of.isLost(); err != nil {
		return true, s.lost(err)
	}
	return false, nil
}

// lost returns what err, a refusal of a task that the worker does not hold, says about
// the ending. After a try without an answer it most often says that this one was
// applied: nobody but the worker can have ended the task while it had the lease. Of a
// task that has reached its deadline the server keeps nothing that would say so.
func (s *settling) lost(err error) error {
	switch {
	case !s.unclear:
		return err
	case s.of.isKept() && !errors.Is(err, domain.ErrTaskExpired):
		return s.refused
	default:
		return &remote.Failure{Sent: true, Err: err}
	}
}

// isRefusal reports whether the server has refused an ending and would do so again.
// The failure of a token source and the answer of a proxy that does not know codeQ
// pass.
func isRefusal(verdict remote.Verdict, err error) bool {
	var refused *domain.Error
	return verdict == remote.Refused && errors.As(err, &refused) && !isSourceError(err)
}

// isHopeless reports whether the server has failed so often to store the ending that
// this seems to be about the task and not about the server.
func (s *settling) isHopeless(err error) bool {
	return errors.Is(err, domain.ErrInternal) && time.Since(s.began) > max(s.of.lease, s.run.timing.patience)
}
