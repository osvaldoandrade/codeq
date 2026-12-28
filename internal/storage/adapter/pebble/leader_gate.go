package pebble

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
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
			d.noteLeadership(ctx, epoch)
			return epoch, nil
		}
		if err := d.gate.wait(ctx, src, epoch); err != nil {
			return 0, err
		}
	}
}

// noteLeadership tells the request of ctx, if it has one, that it passed the
// leader gate of this store in the leadership of epoch: what it reads from
// here may decide its answer, and whoever sends the answer confirms the
// leadership first (leadership.Request).
func (d *DB) noteLeadership(ctx context.Context, epoch uint64) {
	if r := leadership.From(ctx); r != nil {
		r.Note(d, d.markIn(epoch))
	}
}

// markIn returns this moment in the leadership of epoch, which the store has passed
// the barrier of.
func (d *DB) markIn(epoch uint64) leadership.Mark {
	return leadership.Mark{Term: epoch, Number: d.confirmed.begun.Load(), Leads: true}
}

// confirmer is a replicator that can ask the voters of its group whether it
// still leads them. *raft.DB is one.
type confirmer interface {
	leadershipSource
	// ConfirmLeadership returns nil once a majority has taken the node for
	// the leader after the call began, and otherwise an error with the code
	// domain.ErrLeaderUnavailable.
	ConfirmLeadership(ctx context.Context) error
	// SoleVoter reports whether the node is the only voter of the group.
	SoleVoter() bool
	// ReplicateIn is Replicate, and returns the leadership that the batch
	// was proposed in, or 0 when nothing was proposed. A batch that was
	// written was written in that leadership.
	ReplicateIn(repr []byte) (term uint64, err error)
}

// confirmations knows since when the leadership of this store is confirmed.
// The zero value is ready to use.
//
// The commits of the store and the rounds that ask a majority share one
// series of numbers, and each takes the next one when it begins. A request
// remembers the number that was last given out when it came in, and the
// leadership of then (its mark). That leadership is confirmed for it once a
// commit or a round with a higher number has succeeded in it: that one began
// after the request came in, and a majority has agreed to it. No clock is
// involved.
//
// What was agreed to in a leadership stays true when the leadership has
// ended. So the request that wrote keeps its confirmation when the node hands
// the leadership over right after the commit, and is not sent to the new
// leader to be done again.
type confirmations struct {
	// begun is the number of the commit or round that began last.
	begun atomic.Uint64
	// agreed is what a majority has agreed to in the last leadership in
	// which it agreed to anything; nil until then.
	agreed atomic.Pointer[agreed]

	mu sync.Mutex
	// running is the round that asks now, and next the one that begins when
	// that one has ended, for the callers that came in after it began.
	running, next *confirmRound
}

// agreed is what a majority has agreed to in one leadership of this node.
type agreed struct {
	term uint64
	// reached is the highest number of a commit or round that succeeded in
	// the leadership.
	reached atomic.Uint64
	// before is the leadership that had the last success before this one,
	// and what it had reached by then. A request that outlives two of them
	// is rare enough to be asked again.
	beforeTerm, beforeReached uint64
}

// confirmRound is one round that asks a majority, and the callers that wait
// for it.
type confirmRound struct {
	// number is given when the round begins; mu of the confirmations guards
	// it.
	number uint64
	// waiters counts the callers that wait; mu guards it. A round that
	// nobody waits for when its turn comes is not held.
	waiters int
	done    chan struct{} // closed once err is set
	err     error
}

// The values of the result label of codeq_leadership_rounds_total.
const (
	roundConfirmed = "confirmed"
	roundRefused   = "refused"
)

// begin gives a commit its number.
func (c *confirmations) begin() uint64 { return c.begun.Add(1) }

// succeeded records that a majority agreed to the commit or round with a
// number, in the leadership of term. A term of 0 says that nothing was asked
// of them.
func (c *confirmations) succeeded(term, number uint64) {
	for term != 0 {
		now := c.agreed.Load()
		if now != nil && now.term >= term {
			// The word of a leadership that another has followed comes too
			// late to be kept, and whoever needed it asks again.
			if now.term == term {
				raise(&now.reached, number)
			}
			return
		}
		// The first success of a leadership. Terms only grow, so nothing
		// succeeds in an earlier one from now on.
		first := &agreed{term: term}
		first.reached.Store(number)
		if now != nil {
			first.beforeTerm, first.beforeReached = now.term, now.reached.Load()
		}
		if c.agreed.CompareAndSwap(now, first) {
			return
		}
	}
}

// raise sets v to at least n.
func raise(v *atomic.Uint64, n uint64) {
	for {
		old := v.Load()
		if old >= n || v.CompareAndSwap(old, n) {
			return
		}
	}
}

// since reports whether a majority has agreed to something in the leadership
// of a mark that began after the mark.
func (c *confirmations) since(mark leadership.Mark) bool {
	now := c.agreed.Load()
	switch {
	case now == nil:
		return false
	case now.term == mark.Term:
		return now.reached.Load() > mark.Number
	default:
		return now.beforeTerm == mark.Term && now.beforeReached > mark.Number
	}
}

// join returns the round that can confirm a caller with a mark, and counts
// the caller among those that wait for it. That is the running round when it
// began after the mark. Otherwise it is the next one: a round that was
// already asking when the request came in may have its answers from before.
func (c *confirmations) join(src confirmer, mark uint64) *confirmRound {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.running == nil:
		c.running = &confirmRound{done: make(chan struct{})}
		c.start(src, c.running)
	case c.running.number > mark:
	default:
		if c.next == nil {
			c.next = &confirmRound{done: make(chan struct{})}
		}
		c.next.waiters++
		return c.next
	}
	c.running.waiters++
	return c.running
}

// leave takes a caller that has stopped waiting out of a round.
func (c *confirmations) leave(r *confirmRound) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.waiters--
}

// start begins a round. The caller holds mu.
func (c *confirmations) start(src confirmer, r *confirmRound) {
	r.number = c.begun.Add(1)
	// goroutine: ends when the replicator has answered, which it does within
	// its own bound. It outlives a caller that stops waiting, so that the
	// others who wait for the round get its answer.
	go func() {
		// The replicator confirms the leadership it holds when it is asked.
		// That is the one of both readings when they agree; when they do
		// not, the round has confirmed a leadership that nobody can name,
		// and those who wait look again.
		term := src.LeadershipEpoch()
		r.err = src.ConfirmLeadership(context.Background())
		if r.err == nil {
			if src.LeadershipEpoch() == term {
				c.succeeded(term, r.number)
			}
			metrics.LeadershipRoundsTotal.WithLabelValues(roundConfirmed).Inc()
		} else {
			metrics.LeadershipRoundsTotal.WithLabelValues(roundRefused).Inc()
		}
		c.mu.Lock()
		c.running, c.next = c.next, nil
		switch {
		case c.running == nil:
		case c.running.waiters == 0:
			// Everybody who needed it has gone.
			close(c.running.done)
			c.running = nil
		default:
			c.start(src, c.running)
		}
		c.mu.Unlock()
		close(r.done)
	}()
}

// LeadershipMark returns this moment in the leadership of the store, for a
// request that comes in now. See ConfirmLeadership.
func (d *DB) LeadershipMark() leadership.Mark {
	src, ok := d.repl.(leadershipSource)
	if !ok || !src.IsLeader() {
		return leadership.Mark{}
	}
	return leadership.Mark{Term: src.LeadershipEpoch(), Number: d.confirmed.begun.Load(), Leads: true}
}

// ConfirmLeadership is the gate behind every answer to a write that ended
// without a commit. It returns nil once the leadership of since.Term has been
// confirmed after since, and a NotLeaderError otherwise.
//
// RequireCurrentLeader lets a node pass that takes itself for the leader. A
// node whose process stood still does so for a moment after it goes on,
// while the others have elected another leader that has changed the store
// since. A commit of such a node fails. An answer that needs no commit would
// come from a store that is behind: a task that looks as if it still waited,
// the refusal of a result for a task that looks finished (#884).
//
// A commit of this store that began after since and succeeded in the
// leadership of since has confirmed it, so a request that commits never waits
// here, and under load the others ride on the commits around them. That stays
// true when the leadership has ended in the meantime: the request that wrote
// is not refused because the node handed the leadership over right after.
// Without such a commit a majority is asked: once for all the callers that
// wait, and a caller that came in while a round was asking waits for the next
// one. The only voter of a group and a store without Raft pass at once. A
// caller whose context ends stops waiting and leaves the round to the others.
func (d *DB) ConfirmLeadership(ctx context.Context, since leadership.Mark) error {
	src, ok := d.repl.(confirmer)
	if !ok {
		// Standalone, or a replicator that has nobody to ask.
		return d.RequireWriteLeader()
	}
	if !since.Leads {
		return d.notLeader(src)
	}
	for {
		// What a majority agreed to carries its leadership, so a commit of a
		// later one, which the node may have won back meanwhile, says nothing
		// here.
		if d.confirmed.since(since) {
			return nil
		}
		// Nothing yet, and only the leader of that leadership can still ask.
		if src.LeadershipEpoch() != since.Term || !src.IsLeader() {
			return d.notLeader(src)
		}
		if src.SoleVoter() {
			return nil
		}
		if !d.confirmed.ask(ctx, src, since.Number) {
			return d.notLeader(src)
		}
	}
}

// ask waits for the round that can confirm a caller with a mark, and reports
// whether a majority has confirmed in it that the node leads. A caller whose
// context ends stops waiting and leaves the round to the others.
func (c *confirmations) ask(ctx context.Context, src confirmer, mark uint64) bool {
	round := c.join(src, mark)
	metrics.LeadershipWaitsTotal.Inc()
	select {
	case <-ctx.Done():
		c.leave(round)
		return false
	case <-round.done:
		return round.err == nil
	}
}

// stored tells the request of ctx that this store has committed what the
// request answers with, so that its answer stands whatever becomes of the
// leadership afterwards (leadership.Request.Stored). It is for an operation
// with one outcome, called once its commit has succeeded.
func (d *DB) stored(ctx context.Context) { leadership.From(ctx).Stored() }

// storedUnless is stored for a deferred call: it runs when the operation
// returns, and does nothing when *err says that the operation failed.
func (d *DB) storedUnless(ctx context.Context, err *error) {
	if *err == nil {
		d.stored(ctx)
	}
}

// notLeader is the refusal of a node whose leadership was not confirmed. It
// names the leader when the node has learned of another one.
func (d *DB) notLeader(src leadershipSource) error {
	if src.IsLeader() {
		// It still takes itself for the leader, so it knows no better one.
		return &NotLeaderError{db: d}
	}
	return &NotLeaderError{LeaderURL: d.repl.LeaderHTTPAddr(), db: d}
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
