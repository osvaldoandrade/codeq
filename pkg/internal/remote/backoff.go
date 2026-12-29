package remote

import (
	"context"
	"math/rand/v2"
	"time"
)

const (
	firstPause = 50 * time.Millisecond
	// LongestPause is as far as the pauses of a Backoff grow.
	LongestPause = 5 * time.Second
)

// Backoff is the pause between two tries of the same thing: short at first, twice as
// long each time, and LongestPause in the end. Up to half of each one is cut off at
// random, so that clients that failed together do not come back together. The zero
// value is ready to use. It belongs to one goroutine.
type Backoff struct{ step time.Duration }

// Next returns the next pause. The server can have named a time to wait, atLeast,
// and then the pause is not shorter.
func (b *Backoff) Next(atLeast time.Duration) time.Duration {
	draw := rand.N[time.Duration]
	b.step = min(max(firstPause, 2*b.step), LongestPause)
	pause := b.step - draw(b.step/2+1)
	if pause < atLeast {
		pause = atLeast + draw(atLeast/4+1)
	}
	return pause
}

// Wait waits for the next pause. It returns false when ctx ends first.
func (b *Backoff) Wait(ctx context.Context, atLeast time.Duration) bool {
	timer := time.NewTimer(b.Next(atLeast))
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Reset makes the next pause the first one again, after a try that succeeded.
func (b *Backoff) Reset() { b.step = 0 }
