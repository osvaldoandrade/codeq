package ratelimit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// countingLimiter counts how often somebody looks for a token.
type countingLimiter struct {
	*InMemoryLimiter
	looks atomic.Int64
}

func (l *countingLimiter) Allow(ctx context.Context, scope, subject string, bucket Bucket) (Decision, error) {
	l.looks.Add(1)
	return l.InMemoryLimiter.Allow(ctx, scope, subject, bucket)
}

// waitingAPI returns an API whose worker bucket has burst tokens and gets one
// every ten seconds. The time is that of the synctest bubble of t.
func waitingAPI(t *testing.T, burst int) (*API, *countingLimiter) {
	t.Helper()
	limiter := &countingLimiter{InMemoryLimiter: NewInMemoryLimiter()}
	t.Cleanup(func() { _ = limiter.Close() })
	return NewAPI(limiter, Bucket{}, Bucket{RequestsPerMinute: 6, BurstSize: burst}, Bucket{}), limiter
}

// passed is the time since start, without the few nanoseconds that a bucket may
// give a token early.
func passed(start time.Time) time.Duration { return time.Since(start).Round(time.Microsecond) }

// TestWaitingRequestsStandInLine: each token goes to the request that has waited
// longest, and wakes no other one. A request that comes later goes to the end,
// also when others have left the line. Whoever does not wait is told about the
// next token and not about the end of the line.
func TestWaitingRequestsStandInLine(t *testing.T) {
	const burst, waiting, interval = 2, 50, 10 * time.Second
	const last = burst + waiting - 1
	counted := hits(t, Claim)
	synctest.Test(t, func(t *testing.T) {
		ctx, start := t.Context(), time.Now()
		api, limiter := waitingAPI(t, burst)
		served := make(chan int, burst+waiting)
		request := func(i int) {
			go func() {
				if err := api.Wait(ctx, Claim, tenantA); err != nil {
					t.Errorf("request %d: %v", i, err)
				}
				served <- i
			}()
			synctest.Wait() // it has its token or its place in the line
		}
		for i := range last {
			request(i)
		}
		if n := len(served); n != burst {
			t.Fatalf("%d requests went on at once, want the burst of %d", n, burst)
		}
		if refusal := api.Take(ctx, Claim, tenantA); refusal == nil || refusal.RetryAfterSeconds != 10 {
			t.Fatalf("a request that does not wait: %+v, want a refusal for the 10 seconds until the next token", refusal)
		}
		if err := api.Wait(ctx, Claim, tenantB); err != nil || time.Since(start) != 0 {
			t.Fatalf("another tenant waited for %s: %v", time.Since(start), err)
		}

		for i := range burst + waiting {
			got, want := <-served, time.Duration(max(i-burst+1, 0))*interval
			if after := passed(start); got != i || after != want {
				t.Fatalf("request %d went on after %s, want request %d after %s", got, after, i, want)
			}
			if i == burst { // the first one has left the line
				request(last)
			}
		}
		// One look finds the token of a request that does not wait. One that
		// does looks when its turn comes and when its token is there.
		if looks := limiter.looks.Load(); looks > 2*(burst+waiting+2) {
			t.Fatalf("%d looks for a token", looks)
		}
		synctest.Wait()
		if n := len(api.lines.open); n != 0 {
			t.Fatalf("%d lines without a request are still held", n)
		}
	})
	// The one more is the request that did not wait.
	if got := hits(t, Claim) - counted; got != waiting+1 {
		t.Fatalf("the metric counts %v requests over the rate, want %d", got, waiting+1)
	}
}

// TestAWaitEndsWithItsContext: a request that gives up takes no token, wherever
// it stands in the line, and the ones behind it move up.
func TestAWaitEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		api, _ := waitingAPI(t, 1)
		if err := api.Wait(t.Context(), Claim, tenantA); err != nil {
			t.Fatal(err)
		}
		var giveUp [3]context.CancelFunc
		var ended [3]chan error
		for i := range ended {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			giveUp[i], ended[i] = cancel, make(chan error, 1)
			go func() { ended[i] <- api.Wait(ctx, Claim, tenantA) }()
			synctest.Wait()
		}
		time.Sleep(4 * time.Second)
		for _, i := range []int{1, 0} { // from the middle of the line, then its head
			giveUp[i]()
			if err := <-ended[i]; !errors.Is(err, context.Canceled) || time.Since(start) != 4*time.Second {
				t.Fatalf("request %d gave up: %v after %s", i, err, time.Since(start))
			}
		}
		if err := <-ended[2]; err != nil || passed(start) != 10*time.Second {
			t.Fatalf("the last request: %v after %s, want the first token, after 10 seconds", err, passed(start))
		}
		synctest.Wait()
		if n := len(api.lines.open); n != 0 {
			t.Fatalf("%d lines without a request are still held", n)
		}
	})
}
