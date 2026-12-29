package remote

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ErrClosed is what a call returns when its client is closed.
var ErrClosed = errors.New("the client is closed")

// Failure is a request that codeQ did not answer: no node could be reached, the
// connection broke, or something on the way answered in its place.
type Failure struct {
	// Sent says that the request may have reached the server. Then nobody knows
	// whether it was applied, and the failure matches domain.ErrOutcomeUnknown.
	Sent bool
	Err  error
}

func (f *Failure) Error() string { return f.Err.Error() }

// Unwrap returns the reason and, for a request that was sent, the code that the
// server has for the same uncertainty.
func (f *Failure) Unwrap() []error {
	if f.Sent {
		return []error{f.Err, domain.ErrOutcomeUnknown}
	}
	return []error{f.Err}
}

// Verdict is what can be done about a request that failed.
type Verdict int

const (
	// Refused is a request that gets the same answer again. It is also the verdict
	// on every other error, such as that of a token source.
	Refused Verdict = iota
	// Later is a request that was not applied, for a reason that passes by itself.
	Later
	// Unsent is a request that has not reached a server.
	Unsent
	// Unclear is a request that may have been applied.
	Unclear
)

// maybeApplied are the codes of the server that leave the outcome open, or say that a part
// of the request was applied.
var maybeApplied = []error{
	domain.ErrOutcomeUnknown, domain.ErrLeaderForwardTimeout, domain.ErrLeaderForwardInterrupted, domain.ErrInternal,
	domain.ErrPublishIncomplete,
}

// Judge returns the verdict on the error of one try. wait is how long the server
// wants the client to wait, if it has said so.
func Judge(err error) (verdict Verdict, wait time.Duration) {
	var failure *Failure
	if errors.As(err, &failure) {
		if failure.Sent {
			return Unclear, 0
		}
		return Unsent, 0
	}
	if wait, passes := domain.RetryAfter(err); passes {
		return Later, wait
	}
	for _, unclear := range maybeApplied {
		if errors.Is(err, unclear) {
			return Unclear, 0
		}
	}
	return Refused, 0
}

// MayBeApplied reports whether a request that failed with err may have been applied.
func MayBeApplied(err error) bool {
	verdict, _ := Judge(err)
	return verdict == Unclear
}

// Marked returns the error of a request. With unclear it matches
// domain.ErrOutcomeUnknown too, because one of the tries may have been applied. No later
// refusal says that this was not so: the token can end in between, for example.
func Marked(err error, unclear bool) error {
	if unclear {
		return &Failure{Sent: true, Err: err}
	}
	return err
}

// NotHere are the refusals that another node may not have.
func NotHere(err error) bool {
	return errors.Is(err, domain.ErrLeaderUnavailable) || errors.Is(err, domain.ErrAuthUnavailable)
}

// Ended returns why ctx has ended, as an error that matches ctx.Err(). A client that
// was closed is the exception: then it returns ErrClosed alone, because the caller's
// own context goes on.
func Ended(ctx context.Context) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	if errors.Is(cause, ErrClosed) {
		return ErrClosed
	}
	if errors.Is(cause, err) {
		return cause
	}
	return fmt.Errorf("%w: %w", err, cause)
}

// expired is the error of a call that its context has ended, for one that was tried before
// that. It matches both errors.
type expired struct{ ended, last error }

func (e *expired) Error() string { return e.ended.Error() + "; the last try: " + e.last.Error() }

func (e *expired) Unwrap() []error { return []error{e.ended, e.last} }

// Repeat calls try until it succeeds, until the server refuses the request, or until
// ctx ends. The request has to be one that can be applied twice without harm.
//
// Repeat goes on while no node answers, while none leads, and while it is not known
// whether the request was applied. It asks one node after the other, and pauses when it
// has asked them all. The error is Marked.
func Repeat[T any](ctx context.Context, nodes *Addresses, try func() (T, error)) (T, error) {
	past, unclear := NewTries(nodes), false
	for {
		got, err := try()
		if err == nil {
			return got, nil
		}
		unclear = unclear || MayBeApplied(err)
		if err := past.Next(ctx, err); err != nil {
			return got, Marked(err, unclear)
		}
	}
}

// Tries is what a call remembers of the tries of its request. Repeat is all that most
// calls need.
type Tries struct {
	nodes *Addresses
	pause Backoff
	// last is why the last try failed that ctx did not end.
	last error
	// moved counts the nodes that were left.
	moved int
}

// NewTries returns the tries of a request to these nodes, of which there was none yet.
func NewTries(nodes *Addresses) *Tries { return &Tries{nodes: nodes} }

// Next returns nil when the request that has failed with err can be sent again, and the
// error of the call when it cannot. That one is not Marked yet.
func (t *Tries) Next(ctx context.Context, err error) error {
	if ctx.Err() == nil && !Passes(err) {
		return err
	}
	return t.Wait(ctx, err)
}

// Wait is Next for a caller who sends the request again whatever err is. So its error
// says that ctx has ended.
func (t *Tries) Wait(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return t.gaveUp(ctx, err)
	}
	t.last = err
	if Passes(err) {
		if t.moved++; t.moved%t.nodes.Len() != 0 {
			return nil
		}
	}
	if _, atLeast := Judge(err); !t.pause.Wait(ctx, atLeast) {
		return t.gaveUp(ctx, err)
	}
	return nil
}

// Passes reports whether a request that failed with err is sent again by itself. That one
// goes to the next node, which may do better than one that does not answer, that fails or
// that does not reach the leader. A refusal that passes, but not at another node, is for
// the caller to decide about: a full queue, for example, or a rate.
func Passes(err error) bool {
	verdict, _ := Judge(err)
	return verdict == Unsent || verdict == Unclear || NotHere(err)
}

// gaveUp is the error of a call whose context has ended. err is that of its last try,
// which may have ended with it.
func (t *Tries) gaveUp(ctx context.Context, err error) error {
	var cut *expired
	switch {
	case errors.As(err, &cut):
		return cut
	case t.last != nil:
		return &expired{ended: Ended(ctx), last: t.last}
	default:
		return Ended(ctx)
	}
}
