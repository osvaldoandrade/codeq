package pebble

import (
	"context"
	"sync/atomic"
	"time"
)

// pace leads a walk of the reaper over very many records, beside the creates and the
// claims of the shard.
//
// A step of the walk takes time from them. They do not notice a small one with a rest
// behind it, and what has piled up can wait for hours. But the walk must not fall
// behind what comes in, or the store grows for ever. So each step hears how many records
// are due for the walk to gain on that: two for each one that has come in since the last
// step. With one for each, what has piled up could stay for ever.
type pace struct {
	// budget bounds the time of one tick. The next one goes on from there.
	budget time.Duration
	// arrived counts the records that come in, and seen is what it was at the last step.
	arrived *atomic.Int64
	seen    int64
}

// step is what a walk did in one step.
type step struct {
	removed int
	rest    time.Duration // how long it rests now
	last    bool          // whether nothing is left to do
}

// walk lets the walk take one step after the other. It comes back after the last one,
// when the time of the tick is over, and when ctx ends.
func (p *pace) walk(ctx context.Context, take func(due int) (step, error)) (sweepResult, error) {
	p.seen = p.arrived.Load()
	var res sweepResult
	for stop := time.Now().Add(p.budget); ctx.Err() == nil; {
		done, err := take(p.due())
		res.due += done.removed
		res.done += done.removed
		if isNotLeader(err) {
			// The next leader does its own rounds. This node goes on from here when
			// it leads again.
			break
		}
		if err != nil || done.last || time.Now().After(stop) {
			return res, err
		}
		sleep(ctx, done.rest)
	}
	return res, nil
}

// due returns how many records the next step should take.
func (p *pace) due() int {
	arrived := p.arrived.Load()
	more := arrived - p.seen
	p.seen = arrived
	return int(2 * more)
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
