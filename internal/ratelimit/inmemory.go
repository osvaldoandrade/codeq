package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// InMemoryLimiter is a process-local token-bucket rate limiter. Each
// (scope, subject) pair gets its own bucket. There is no
// cross-process coordination: in a cluster of N codeq nodes the
// effective per-tenant ceiling is N × bucket.RequestsPerMinute. That
// is acceptable for typical codeq deployments (legitimate clients
// don't get rebalanced across nodes mid-burst), and avoids dragging a
// Redis dependency into the pure-Pebble path.
//
// Without this, the pebble code path used a noopLimiter that allowed
// everything — silent foot-gun if operators configured rate limits
// expecting them to work. This limiter ENFORCES the configured limits
// per-node so the configuration takes effect.
//
// Concurrency model: a top-level mutex protects buckets map; each
// bucket carries its own mutex for the refill+decrement critical
// section. For typical workloads with one bucket per JWT subject the
// per-bucket mutex never contends.
//
// Bucket GC: a background loop drops the buckets that are idle and full
// again, so the map stays bounded under churn. Such a bucket is no
// different from a new one.
type InMemoryLimiter struct {
	mu      sync.RWMutex
	buckets map[string]*memBucketState
	now     func() time.Time

	stopOnce sync.Once
	stopCh   chan struct{}
}

type memBucketState struct {
	mu sync.Mutex
	*TokenBucket
}

// NewInMemoryLimiter constructs an in-memory limiter and starts a
// janitor goroutine that reaps idle buckets. Call Close on shutdown
// to stop the janitor.
func NewInMemoryLimiter() *InMemoryLimiter {
	l := &InMemoryLimiter{
		buckets: make(map[string]*memBucketState),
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
// d is the minimum wait until a token would be available.
func (l *InMemoryLimiter) Allow(ctx context.Context, scope string, subject string, bucket Bucket) (Decision, error) {
	if l == nil || !bucket.Enabled() {
		return Decision{Allowed: true}, nil
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "default"
	}
	subject = strings.TrimSpace(subject)
	if subject == "" {
		subject = "unknown"
	}
	key := fmt.Sprintf("%s:%s", scope, sha256Hex(subject))

	ratePerSec := float64(bucket.RequestsPerMinute) / 60.0
	capacity := float64(bucket.BurstSize)

	state := l.bucketFor(key, ratePerSec, capacity)
	state.mu.Lock()
	defer state.mu.Unlock()

	// Capacity can change on the fly (operator reconfig), and a downward
	// change takes effect without restart.
	now := l.now()
	state.Configure(ratePerSec, capacity, now)
	if state.Take(now) {
		_ = ctx
		return Decision{Allowed: true}, nil
	}
	// Not enough tokens. Round the wait for the next one up to whole
	// seconds so clients don't poll busy.
	secs := math.Ceil(state.Wait(now).Seconds())
	return Decision{Allowed: false, RetryAfter: time.Duration(secs) * time.Second}, nil
}

func (l *InMemoryLimiter) bucketFor(key string, ratePerSec, capacity float64) *memBucketState {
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
