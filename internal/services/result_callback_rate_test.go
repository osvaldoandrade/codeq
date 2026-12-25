package services

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
)

// lateToken is a limiter that has a token for the third look.
type lateToken struct{ looks []time.Time }

func (l *lateToken) Allow(context.Context, string, string, ratelimit.Bucket) (ratelimit.Decision, error) {
	l.looks = append(l.looks, time.Now())
	return ratelimit.Decision{Allowed: len(l.looks) == 3, RetryAfter: 10 * time.Millisecond}, nil
}

// accepting is a receiver of webhooks that takes every one.
type accepting struct{}

func (accepting) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

// TestAWaitingCallbackLooksForATokenOnceASecond: however soon the next token
// comes, because every callback that waits for it wakes up.
func TestAWaitingCallbackLooksForATokenOnceASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, limiter := time.Now(), &lateToken{}
		svc, ok := NewResultCallbackService(slog.Default(), "", 1, 1, 1, limiter, ratelimit.Bucket{RequestsPerMinute: 6000, BurstSize: 1}, &http.Client{Transport: accepting{}}).(*resultCallbackService)
		if !ok {
			t.Fatal("unexpected callback service type")
		}
		svc.sendWithRetry(t.Context(), "render", "http://hooks.example.com/done", []byte(`{}`))
		if len(limiter.looks) != 3 || time.Since(start) != 2*time.Second {
			t.Fatalf("%d looks in %s, want 3 in 2 seconds", len(limiter.looks), time.Since(start))
		}
	})
}
