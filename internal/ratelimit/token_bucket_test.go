package ratelimit

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestTokenBucketHoldsTheBurstAndFillsAtTheRate(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := NewTokenBucket(10, 3, now)
	taken := func() (n int) {
		for b.Take(now) {
			n++
		}
		return n
	}
	if n := taken(); n != 3 {
		t.Fatalf("a new bucket gave %d tokens, want the burst of 3", n)
	}
	if wait := b.Wait(now); wait != 100*time.Millisecond {
		t.Fatalf("the next of 10 tokens a second comes in %s", wait)
	}
	now = now.Add(99 * time.Millisecond)
	if b.Take(now) {
		t.Fatal("a token came early")
	}
	now = now.Add(time.Millisecond)
	if n := taken(); n != 1 {
		t.Fatalf("%d tokens after the time for one", n)
	}
	now = now.Add(time.Hour)
	if !b.Full(now) || taken() != 3 {
		t.Fatal("an idle bucket holds more or less than its burst")
	}
	now = now.Add(-time.Hour) // a clock that was set back
	if b.Take(now) || b.Wait(now) != 100*time.Millisecond {
		t.Fatal("tokens appeared while the clock went back")
	}
}

// drain takes tokens until there are none and returns how many there were.
func drain(b *TokenBucket, now time.Time) int {
	n := 0
	for b.Take(now) {
		n++
	}
	return n
}

func TestTokenBucketTakesBackATokenThatWasNotUsed(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := NewTokenBucket(1, 2, now)
	b.Return(now)
	if n := drain(b, now); n != 2 {
		t.Fatalf("a token was returned to a full bucket, and it held %d", n)
	}
	b.Return(now)
	if b.Full(now) {
		t.Fatal("one token of two is a full bucket")
	}
	if n := drain(b, now); n != 1 {
		t.Fatalf("one token was returned and %d could be taken", n)
	}
}

func TestTokenBucketFollowsItsConfiguration(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := NewTokenBucket(1, 10, now)
	b.Configure(100, 2, now)
	if n := drain(b, now); n != 2 {
		t.Fatalf("the burst is 2 now and the bucket still held %d", n)
	}
	if wait := b.Wait(now); wait != 10*time.Millisecond {
		t.Fatalf("the next token at the new rate comes in %s", wait)
	}
	b.Configure(100, 50, now)
	if b.Take(now) {
		t.Fatal("a larger burst came with tokens")
	}
	if now = now.Add(time.Second); !b.Full(now) {
		t.Fatal("the bucket did not fill up to the larger burst")
	}
}

// Whoever waits for exactly as long as it was told gets the token, however odd
// the rate is, and over a long time the bucket gives neither more nor fewer
// tokens than its rate.
func TestTokenBucketKeepsItsPromise(t *testing.T) {
	t.Parallel()
	for _, rate := range []float64{0.001, 0.3, 1, 3, 7.7, 1000. / 3, 99999} {
		var b *TokenBucket
		start := time.Now()
		now := start
		burst := 0
		for b = NewTokenBucket(rate, max(1, rate), now); b.Take(now); {
			burst++
		}
		if want := int(max(1, rate)); burst != want {
			t.Fatalf("rate %v: a burst of %d, want %d", rate, burst, want)
		}
		const tokens = 10000
		for i := range tokens {
			wait := b.Wait(now)
			if early := time.Duration(rand.Int64N(int64(wait))); b.Take(now.Add(early)) {
				t.Fatalf("rate %v: token %d came %s early", rate, i, wait-early)
			}
			if now = now.Add(wait); !b.Take(now) {
				t.Fatalf("rate %v: token %d is not there after %s", rate, i, wait)
			}
		}
		if got := tokens / now.Sub(start).Seconds(); got > rate*1.0001 || got < rate*0.9999 {
			t.Fatalf("rate %v: %v tokens a second", rate, got)
		}
	}
}
