package domain

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRetryAfter(t *testing.T) {
	t.Parallel()
	unavailable := &Error{Code: "leader_unavailable", Message: "text of another release"}
	for name, tc := range map[string]struct {
		err  error
		wait time.Duration
		ok   bool
	}{
		"nothing failed":              {},
		"a code whose reason passes":  {err: ErrQueueFull, wait: 5 * time.Second, ok: true},
		"decoded from an answer":      {err: unavailable, wait: time.Second, ok: true},
		"wrapped":                     {err: fmt.Errorf("create: %w", unavailable), wait: time.Second, ok: true},
		"a node without a shard":      {err: ErrNotLeader, wait: time.Second, ok: true},
		"the server names a time":     {err: &Error{Code: "rate_limited", RetryAfter: 7 * time.Second}, wait: 7 * time.Second, ok: true},
		"next to a context that ends": {err: fmt.Errorf("%w: %w", context.DeadlineExceeded, unavailable), wait: time.Second, ok: true},

		"a code of a later release":           {err: &Error{Code: "future_code"}},
		"a code of a later release that says": {err: &Error{Code: "future_code", RetryAfter: 2 * time.Second}, wait: 2 * time.Second, ok: true},

		"a refusal":               {err: ErrQuotaExceeded},
		"a failure of the server": {err: ErrInternal},
		"an unknown outcome":      {err: ErrOutcomeUnknown},
		"an error without a code": {err: errors.New("connection reset by peer")},
		// The second failure of one request decides nothing when the first
		// one leaves the outcome open.
		"an unknown outcome and a code that passes": {err: errors.Join(unavailable, ErrOutcomeUnknown)},
	} {
		if wait, ok := RetryAfter(tc.err); wait != tc.wait || ok != tc.ok {
			t.Errorf("%s: RetryAfter(%v) = %v, %v; want %v, %v", name, tc.err, wait, ok, tc.wait, tc.ok)
		}
	}
}
