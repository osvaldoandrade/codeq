package ratelimit

import (
	"context"
	"sync"
	"time"
)

// InMemoryLimiter is a token-bucket rate limiter of one process. Each
// (scope, subject) pair has its own bucket. The nodes of a cluster do not
// share buckets. The leader handles the requests that are limited, so its
// buckets are the ones that count, and a new leader starts with full ones.
//
// Concurrency model: a top-level mutex protects buckets map; each
// bucket carries its own mutex for the refill+decrement critical
// section.
//
// Bucket GC: a background loop drops the buckets that are idle and full
// again, so the map stays bounded under churn. Such a bucket is no
// different from a new one.
type InMemoryLimiter struct {
	mu      sync.RWMutex
	buckets map[bucketKey]*memBucketState
	now     func() time.Time

	stopOnce sync.Once
	stopCh   chan struct{}
}

type bucketKey struct{ scope, subject string }

type memBucketState struct {
	mu sync.Mutex
	*TokenBucket
}

// NewInMemoryLimiter constructs an in-memory limiter and starts a
// janitor goroutine that reaps idle buckets. Call Close on shutdown
// to stop the janitor.
func NewInMemoryLimiter() *InMemoryLimiter {
	l := &InMemoryLimiter{
		buckets: make(map[bucketKey]*memBucketState),
		now:     time.Now,
		stopCh:  make(chan struct{}),
	}
	go l.janitor()
	return l
}

// Close stops the janitor goroutine. Idempotent.
func (l *InMemoryLimiter) Close() error {
	if l == nil {
		return nil
	}
	l.stopOnce.Do(func() { close(l.stopCh) })
	return nil
}

// Allow consumes one token from the bucket identified by (scope,
// subject). Returns Decision{Allowed: true} when a token was
// available; otherwise Decision{Allowed: false, RetryAfter: d} where
// d is the wait until a token would be available.
func (l *InMemoryLimiter) Allow(_ context.Context, scope string, subject string, bucket Bucket) (Decision, error) {
	if l == nil || !bucket.Enabled() {
		return Decision{Allowed: true}, nil
	}
	ratePerSec := float64(bucket.RequestsPerMinute) / 60.0
	capacity := float64(bucket.BurstSize)

	state := l.bucketFor(bucketKey{scope: scope, subject: subject}, ratePerSec, capacity)
	state.mu.Lock()
	defer state.mu.Unlock()

	// Capacity can change on the fly (operator reconfig), and a downward
	// change takes effect without restart.
	now := l.now()
	state.Configure(ratePerSec, capacity, now)
	if state.Take(now) {
		return Decision{Allowed: true}, nil
	}
	return Decision{Allowed: false, RetryAfter: state.Wait(now)}, nil
}

func (l *InMemoryLimiter) bucketFor(key bucketKey, ratePerSec, capacity float64) *memBucketState {
	l.mu.RLock()
	state, ok := l.buckets[key]
	l.mu.RUnlock()
	if ok {
		return state
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if state, ok = l.buckets[key]; ok {
		return state
	}
	state = &memBucketState{TokenBucket: NewTokenBucket(ratePerSec, capacity, l.now())}
	l.buckets[key] = state
	return state
}

// janitor runs gcOnce from time to time.
func (l *InMemoryLimiter) janitor() {
	const (
		tick          = 5 * time.Minute
		idleThreshold = 10 * time.Minute
	)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-t.C:
			l.gcOnce(idleThreshold)
		}
	}
}

// gcOnce drops every bucket that nobody used for idleThreshold and that is full
// again. One that is not full stays: a new bucket in its place would give the
// subject a whole burst before its time.
func (l *InMemoryLimiter) gcOnce(idleThreshold time.Duration) {
	now := l.now()
	cutoff := now.Add(-idleThreshold)
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, state := range l.buckets {
		state.mu.Lock()
		unused := state.filled.Before(cutoff) && state.Full(now)
		state.mu.Unlock()
		if unused {
			delete(l.buckets, key)
		}
	}
}

// Compile-time check.
var _ Limiter = (*InMemoryLimiter)(nil)
