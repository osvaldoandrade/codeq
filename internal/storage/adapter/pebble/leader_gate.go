package pebble

import (
	"context"
	"sync"
	"sync/atomic"
)

// leaderGate remembers the leadership whose Raft barrier this store has
// passed. The zero value is ready to use.
type leaderGate struct {
	// passed is the leadership epoch whose barrier completed, plus one; zero
	// until the first one does.
	passed atomic.Uint64
	// entered, when set, runs when the barrier of a leadership has completed,
	// before the first caller passes the gate.
	entered func()

	mu     sync.Mutex
	flight *barrierFlight
}

// barrierFlight is one barrier in progress and the callers that wait for it.
type barrierFlight struct {
	epoch uint64
	done  chan struct{} // closed once err is set
	err   error
}

// join returns the barrier in progress, or starts the one of epoch.
func (g *leaderGate) join(src leadershipSource, epoch uint64) *barrierFlight {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.flight != nil {
		return g.flight
	}
	f := &barrierFlight{epoch: epoch, done: make(chan struct{})}
	g.flight = f
	// goroutine: ends when Raft answers the barrier: applied, not leader any
	// more, or shut down. It outlives a caller that stops waiting, so the
	// next one finds the work done instead of starting over.
	go func() {
		f.err = src.Barrier(context.Background())
		// Terms only grow, so an unchanged epoch means the barrier was
		// committed in it.
		if f.err == nil && src.LeadershipEpoch() == epoch {
			if g.entered != nil {
				g.entered()
			}
			g.passed.Store(epoch + 1)
		}
		g.mu.Lock()
		g.flight = nil
		g.mu.Unlock()
		close(f.done)
	}()
	return f
}

// wait sits out the barrier in progress, or the one it starts for epoch. It
// fails when ctx ends, or when the barrier failed although this node still
// holds the leadership of epoch. In every other case the caller looks again:
// a barrier of an earlier leadership says nothing about this one, and a lost
// leadership is reported by RequireWriteLeader, with the new leader's address.
func (g *leaderGate) wait(ctx context.Context, src leadershipSource, epoch uint64) error {
	f := g.join(src, epoch)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
	}
	if f.epoch == epoch && src.IsLeader() && src.LeadershipEpoch() == epoch {
		return f.err
	}
	return nil
}

// RequireCurrentLeader is the gate in front of every read that decides a
// write. It is RequireWriteLeader plus one guarantee: the store holds
// everything the earlier leaders of the Raft group committed.
//
// IsLeader answers true from the moment this node wins the election, while
// the entries its predecessor committed may still wait in the log for the
// state machine to apply them. A read in between misses writes that were
// acknowledged, and a write decided from it repeats or overwrites them
// (#814). So the order is gate, read, write.
//
// The first caller of a leadership waits for a Raft barrier, which completes
// once the state machine has applied the whole log; callers that arrive
// meanwhile share it, each for as long as its context lasts. Every later call
// in the same leadership is three atomic loads. A node that does not lead
// gets a NotLeaderError; standalone Pebble passes at once.
func (d *DB) RequireCurrentLeader(ctx context.Context) error {
	_, err := d.currentLeadership(ctx)
	return err
}

// currentLeadership is RequireCurrentLeader that also names the leadership
// whose barrier the store has passed.
func (d *DB) currentLeadership(ctx context.Context) (uint64, error) {
	src, ok := d.repl.(leadershipSource)
	if !ok {
		// Standalone, or a replicator without a log to catch up with.
		return 0, d.RequireWriteLeader()
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		// Leadership first, epoch second: an epoch the barrier has passed was
		// a leadership of this node, and no later one has begun.
		if err := d.RequireWriteLeader(); err != nil {
			return 0, err
		}
		epoch := src.LeadershipEpoch()
		if d.gate.passed.Load() == epoch+1 {
			return epoch, nil
		}
		if err := d.gate.wait(ctx, src, epoch); err != nil {
			return 0, err
		}
	}
}

// RequireCurrentLeader is the leader gate of the shard that holds the task.
func (r *TaskRepository) RequireCurrentLeader(ctx context.Context, _ string) error {
	return r.db.RequireCurrentLeader(ctx)
}

// RequireCurrentLeader is the leader gate of the shard that holds the task.
func (r *ResultRepository) RequireCurrentLeader(ctx context.Context, _ string) error {
	return r.db.RequireCurrentLeader(ctx)
}

// RequireCurrentLeader routes to the shard that owns taskID.
func (s *ShardedTaskRepository) RequireCurrentLeader(ctx context.Context, taskID string) error {
	return s.shards[s.shardOf(taskID)].RequireCurrentLeader(ctx, taskID)
}

// RequireCurrentLeader routes to the shard that owns taskID.
func (s *ShardedResultRepository) RequireCurrentLeader(ctx context.Context, taskID string) error {
	return s.shards[s.shardOf(taskID)].RequireCurrentLeader(ctx, taskID)
}

// currentIfLeading is the leader gate for a shard a create only consults and
// does not write: the one an idempotency key hashes to in its legacy form, and
// the one of a task that was not placed on the shard of its key. A shard this
// node leads must be current; one led elsewhere is read as this node holds it,
// because no single node need lead both.
func (r *TaskRepository) currentIfLeading(ctx context.Context) error {
	if err := r.db.RequireCurrentLeader(ctx); err != nil && !isNotLeader(err) {
		return err
	}
	return nil
}
