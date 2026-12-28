package workerclient

import (
	"context"
	"fmt"
	"slices"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file is about the error events of the server. Nearly every one says that
// the claim for a Ready has failed. The server then forgets the Ready, so the slot
// behind it has to send another one.

// maxIdleBackoff is as far as Config.IdleBackoff grows.
const maxIdleBackoff = 5 * time.Second

// failures are the claims that have failed since claims last worked.
type failures struct {
	count int
	codes []string // each is logged once
	last  time.Time
}

// serverError handles an error event. The code tells which of three it is:
//
//   - A claim is refused for good, because what a slot asks for, the token and its
//     scopes stay the same as long as the stream. serverError returns the error
//     that ends Run.
//   - Another message is refused. A token can lack the scope for a result, a nack,
//     a defer or an abandon. Before the first task the client has sent none of
//     these, so a missing scope is the one to claim then. And a server before
//     v0.6.0 does not know a Defer. The server still holds all Readys: if a slot
//     sent another one, it would hold one too many from then on.
//   - A claim has failed. The slot asks again.
func (s *session) serverError(ctx context.Context, e *workerpb.ServerError) error {
	noScope := e.Code == domain.ErrForbidden.Code || e.Code == codes.PermissionDenied.String()
	final := []string{domain.ErrInvalidRequest.Code, domain.ErrEventTypeNotAllowed.Code, domain.ErrUnauthorized.Code}
	switch {
	case slices.Contains(final, e.Code), noScope && !s.served:
		return fmt.Errorf("workerclient: the server refused the claim: %w", &domain.Error{Code: e.Code, Message: e.Message})
	case noScope, e.Code == codes.InvalidArgument.String():
		s.log.Warn("workerclient: the server refused a message", "code", e.Code, "msg", e.Message)
	default:
		s.claimFailed(e)
		s.assign(ctx, nil)
	}
	return nil
}

// claimFailed counts a claim that failed. The slots of a worker mostly fail
// together, and again and again, so only the first failure with a code is logged.
func (s *session) claimFailed(e *workerpb.ServerError) {
	if !slices.Contains(s.failed.codes, e.Code) {
		s.failed.codes = append(s.failed.codes, e.Code)
		s.log.Warn("workerclient: claims fail, the slots ask again after a pause",
			"code", e.Code, "msg", e.Message)
	}
	s.failed.count++
	s.failed.last = time.Now()
}

// tasksCame notes that the server has handed out tasks. Claims work again when that
// happens and none has failed for as long as the longest pause: each slot has asked
// again since. If the first task were enough, a server that fails every other claim
// would fill the log.
func (s *session) tasksCame() {
	s.served = true
	if s.failed.count == 0 || time.Since(s.failed.last) < s.cfg.longestPause() {
		return
	}
	s.log.Info("workerclient: claims work again",
		"failed", s.failed.count, "lastFailed", s.failed.last)
	s.failed = failures{}
}

// longestPause is how long a slot waits at most before it asks again.
func (c *Config) longestPause() time.Duration { return max(c.IdleBackoff, maxIdleBackoff) }

// nextPause returns the pause of a slot whose Ready brought no task. last is its
// pause before that Ready, or zero if a task came before it.
func (c *Config) nextPause(last time.Duration) time.Duration {
	return min(max(c.IdleBackoff, 2*last), c.longestPause())
}

// pause waits for d, and reports false when no more tasks come. Up to half of d
// is cut off at random, so that slots and workers that failed together do not all
// come back together.
func (s *session) pause(d time.Duration) bool {
	timer := time.NewTimer(d - s.draw(d/2+1))
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-s.drained:
		return false
	case <-s.ended:
		return false
	}
}
