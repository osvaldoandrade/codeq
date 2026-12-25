package ratelimit

import (
	"math"
	"time"
)

// TokenBucket is the arithmetic of a token bucket: it gains rate tokens per
// second and holds at most burst. It has neither a lock nor a clock. Whoever
// owns it guards it and says what time it is.
type TokenBucket struct {
	rate, burst float64
	tokens      float64
	filled      time.Time // when tokens was counted
}

// tokenSlack is how much of a token may be missing from a whole one. Adding up
// fractions leaves errors of this kind, and a caller that waited for exactly the
// time it was told to must not be turned away for one.
const tokenSlack = 1e-9

// NewTokenBucket returns a full bucket. rate has to be positive and burst at
// least 1.
func NewTokenBucket(rate, burst float64, now time.Time) *TokenBucket {
	return &TokenBucket{rate: rate, burst: burst, tokens: burst, filled: now}
}

// Configure changes the rate and the burst. Tokens over a smaller burst are
// lost, and a larger one fills at the new rate.
func (b *TokenBucket) Configure(rate, burst float64, now time.Time) {
	if b.rate == rate && b.burst == burst {
		return
	}
	b.fill(now)
	b.rate, b.burst = rate, burst
	b.tokens = min(b.tokens, burst)
}

// Take takes a token and reports whether there was one.
func (b *TokenBucket) Take(now time.Time) bool {
	if b.Wait(now) > 0 {
		return false
	}
	b.tokens = max(0, b.tokens-1)
	return true
}

// Wait returns how long it takes until the bucket holds a token. It is zero when
// there is one now.
func (b *TokenBucket) Wait(now time.Time) time.Duration {
	b.fill(now)
	missing := 1 - b.tokens
	if missing <= tokenSlack {
		return 0
	}
	// Half the slack, so that the token is there after the wait although the
	// addition is not exact, and rounding up adds no needless nanosecond.
	return time.Duration(math.Ceil((missing - tokenSlack/2) / b.rate * float64(time.Second)))
}

// Return puts back a token that was taken for nothing.
func (b *TokenBucket) Return(now time.Time) {
	b.fill(now)
	b.tokens = min(b.burst, b.tokens+1)
}

// Full reports whether the bucket holds as much as a new one.
func (b *TokenBucket) Full(now time.Time) bool {
	b.fill(now)
	return b.tokens >= b.burst-tokenSlack
}

func (b *TokenBucket) fill(now time.Time) {
	if elapsed := now.Sub(b.filled); elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed.Seconds()*b.rate)
	}
	b.filled = now
}
