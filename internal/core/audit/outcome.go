package audit

import "github.com/osvaldoandrade/codeq/pkg/domain"

// Answer is how the request of an action ended. The zero value is a success.
type Answer struct {
	// Code is the error code that the client got.
	Code string
	// Relayed says that another node ran the request and answered it. The
	// record is written there.
	Relayed bool
	// Cut says that nobody got an answer: the client had left, or the handler
	// panicked.
	Cut bool
}

// Verdict says what is left to do for the record of an action that ended.
type Verdict int

const (
	// Silent means that there is nothing to tell. The action changed nothing
	// and no rule refused it, or another node ran it.
	Silent Verdict = iota
	// Settled means that the record needs no write of its own. The batch of
	// the action carries it, or the trail takes no records yet.
	Settled
	// Owed means that the record has to be written now.
	Owed
)

// Close decides what the trail says about the action, now that its request was
// answered with answer.
func (e *Entry) Close(answer Answer) (Record, Verdict) {
	if e == nil {
		return Record{}, Silent
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	end := endingOf(answer)
	if e.interrupted {
		end = stopped
	}
	outcome, told := e.outcome(end)
	if !told {
		return Record{}, Silent
	}
	e.stamp()
	e.record.Outcome, e.record.Code = outcome, answer.Code
	switch outcome {
	case Refused:
		// The batch that carries the record, if there was one, was refused
		// with the action. The target stays at the version it had.
		e.staged, e.record.VersionAfter = false, 0
	case Succeeded:
		// An error that came after the action is not about it.
		e.record.Code = ""
	default:
	}
	if e.staged || !e.kept {
		return e.record, Settled
	}
	return e.record, Owed
}

// outcome returns the outcome of an action whose request ended so, and false
// when there is nothing to tell.
func (e *Entry) outcome(end ending) (Outcome, bool) {
	switch {
	case e.handedOn:
		return "", false
	case e.applied:
		return Succeeded, !e.unchanged
	case end == refused && e.changes == 0:
		return Refused, true
	case e.unchanged:
		return "", false
	case end == unsure:
		return Unknown, true
	case end == done:
		return Succeeded, !e.counted || e.changes > 0
	default: // it stopped on the way, and says so if anything came of it
		return Partial, e.changes > 0 || e.announced
	}
}

// ending is what an answer says about the action of its request.
type ending int

const (
	// done: the action ran to its end.
	done ending = iota
	// refused: the action was looked at, and a rule did not allow it.
	refused
	// unsure: a write of the action has no known outcome.
	unsure
	// stopped: the action did not run, or not to its end, and no rule is the
	// reason.
	stopped
)

func endingOf(answer Answer) ending {
	switch {
	case answer.Relayed || answer.Cut || stops[answer.Code]:
		return stopped
	case answer.Code == "":
		return done
	case answer.Code == domain.ErrOutcomeUnknown.Code:
		return unsure
	default:
		return refused
	}
}

// stops holds the codes that are not the decision of a rule about the action:
// the request was malformed or its token was not enough, no leader took it, or
// the server failed. Every other code is one, also a code that is added later,
// so a new rule cannot refuse an action without a record.
var stops = map[string]bool{
	domain.ErrInvalidRequest.Code:  true,
	domain.ErrPayloadTooLarge.Code: true,

	domain.ErrUnauthorized.Code:       true,
	domain.ErrForbidden.Code:          true,
	domain.ErrBindingScopeDenied.Code: true,
	domain.ErrRouteNotAllowed.Code:    true,
	domain.ErrRateLimited.Code:        true,

	domain.ErrLeaderUnavailable.Code:  true,
	domain.ErrNotLeader.Code:          true,
	domain.ErrAuthUnavailable.Code:    true,
	domain.ErrFeatureUnavailable.Code: true,
	domain.ErrNotReady.Code:           true,
	// The new member still catches up, and the same request goes on from there.
	domain.ErrMemberNotReady.Code: true,
	// So does a publish, which is no administrative action.
	domain.ErrPublishIncomplete.Code: true,

	// The leader has the request, or may have it, and writes the record.
	domain.ErrLeaderForwardInterrupted.Code: true,
	domain.ErrLeaderForwardTimeout.Code:     true,

	domain.ErrInternal.Code: true,
}
