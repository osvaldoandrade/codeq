package pebble

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds how the leader goes through the finished tasks of a shard and
// removes the ones whose time is over (retention.go).

const (
	// retentionBudget bounds the time of one tick. The next one goes on from there.
	retentionBudget = 30 * time.Second
	// retentionRestart is how long a walk trusts what it remembers. The next
	// one then looks at everything again. That is one pass over the entries
	// of tasks that are still kept, and one to find the old commands.
	retentionRestart = time.Hour
	// retentionRest is how many times as long as a step took the walk rests after it. With
	// one time the claims took longer, and with three they were no faster (#946). See
	// restAfter.
	retentionRest = 2
)

// retentionWalk goes through the finished tasks of one shard, round after round, and
// removes what has been kept long enough. Only the goroutine of its loop uses it.
type retentionWalk struct {
	db   *DB
	pace pace
	// chunk is retentionChunk, which a step removes. Tests change it.
	chunk int
	// line has the parts that the walk still has to look at in this round. One with more
	// in it than a step removes goes to the end, so that it does not hold up the others.
	line []finishedPart
	// reached is how far the walk has come in a part: the tasks before it are gone.
	// Without it every round would pass all the failed tasks of two weeks to find the
	// completed ones of a day.
	reached map[finishedPart][]byte
	// old are the commands that no seek finds.
	old []domain.Command
	// begun is when reached was empty, and epoch the leadership of then.
	// Another leader finishes tasks by its own clock, which can be behind.
	begun time.Time
	epoch uint64
}

func newRetentionWalk(db *DB) *retentionWalk {
	return &retentionWalk{db: db, pace: pace{budget: retentionBudget, arrived: &db.tasksFinished}, chunk: retentionChunk}
}

// run goes on with the round, or begins one. It comes back when it has removed all
// tasks whose time is over at now, when its own time is over, and when ctx ends.
func (w *retentionWalk) run(ctx context.Context, now time.Time) (sweepResult, error) {
	if !w.db.indexesRetention() {
		return sweepResult{}, nil
	}
	if err := w.begin(ctx, now); err != nil {
		return sweepResult{}, err
	}
	return w.pace.walk(ctx, func(due int) (step, error) { return w.step(ctx, now, due) })
}

// begin starts a round, unless the last tick left something to look at. When it is
// time to, or under another leader, the walk forgets how far it came.
func (w *retentionWalk) begin(ctx context.Context, now time.Time) error {
	epoch := w.db.leadershipEpoch()
	if epoch != w.epoch {
		w.reached, w.line = nil, nil
	}
	if w.reached == nil || now.Sub(w.begun) >= retentionRestart {
		old, err := w.db.oldCommands()
		if err != nil {
			return err
		}
		w.reached, w.old, w.begun, w.epoch = map[finishedPart][]byte{}, old, now, epoch
	}
	if len(w.line) > 0 {
		return nil
	}
	queues, err := w.db.finishedQueues(ctx, w.old)
	if err != nil {
		return err
	}
	for _, queue := range queues {
		w.line = append(w.line, partsOf(queue)...)
	}
	w.db.behind.begin(epoch, w.line)
	return nil
}

// step removes a chunk of tasks. When that fails, the next round finds them again. due
// tells how many should go for the walk to gain on the ones that finish.
func (w *retentionWalk) step(ctx context.Context, now time.Time, due int) (step, error) {
	began := time.Now()
	epoch, err := w.db.currentLeadership(ctx)
	if err == nil && epoch != w.epoch {
		err = &NotLeaderError{} // the walk remembers what was so in another leadership
	}
	if err != nil {
		return step{}, err
	}
	entries, looked, failed := w.look(ctx, now, w.chunk)
	removed, err := w.db.dropOverdue(epoch, entries)
	if err != nil {
		return step{}, err
	}
	for i := range looked {
		w.reached[looked[i].finishedPart] = looked[i].start
		if !looked[i].left() {
			w.db.behind.caughtUp(looked[i].finishedPart)
		}
	}
	return step{removed: removed, rest: restAfter(time.Since(began), removed, due), last: len(w.line) == 0}, failed
}

// restAfter returns how long to rest after a step that took so long and removed so many
// tasks.
//
// The creates and the claims need the disk too, so the walk rests longer than it works.
// But a shard that removes fewer tasks than finish fills its volume, and that is worse than
// slower claims. So it does not rest when the step has not removed what was due.
func restAfter(took time.Duration, removed, due int) time.Duration {
	if removed < due {
		return 0
	}
	return retentionRest * took
}

// look returns up to size entries of tasks whose time is over, from one part after the
// other, and what it looked at. It ends early when it has looked at very much.
func (w *retentionWalk) look(ctx context.Context, now time.Time, size int) (entries [][]byte, looked []overdue, err error) {
	for passed := 0; len(w.line) > 0 && len(entries) < size && passed < retentionScan; {
		part := w.line[0]
		w.line = w.line[1:]
		over, found, err := w.overdue(ctx, part, now, size-len(entries))
		if err != nil {
			// The next round tries the queue again. Until then it must not hold up the
			// ones behind it.
			w.line = slices.DeleteFunc(w.line, func(other finishedPart) bool { return other.queue == part.queue })
			return entries, looked, err
		}
		entries, looked = append(entries, found...), append(looked, over)
		passed += 1 + over.looked
		if over.left() {
			w.line = append(w.line, part)
			break
		}
	}
	return entries, looked, nil
}

// overdue looks at one part from where the walk has come to.
func (w *retentionWalk) overdue(ctx context.Context, part finishedPart, now time.Time, limit int) (overdue, [][]byte, error) {
	policy, err := w.db.policyFor(ctx, domain.Command(part.queue.command), part.queue.tenantID)
	if err != nil {
		return overdue{}, nil, err
	}
	over := part.overdueAt(policy.Policy, now)
	if reached := w.reached[part]; reached != nil {
		over.start = reached
	}
	if !over.left() {
		return over, nil, nil
	}
	entries, err := over.scan(limit)
	if len(entries) > 0 {
		w.db.behind.found(part, over.since)
	}
	return over, entries, err
}

// ---------- how far it is behind ----------

// retentionBehind has the parts of a shard in which the walk has found tasks whose time
// is over, and has not come to the last of them.
type retentionBehind struct {
	mu sync.Mutex
	// epoch is the leadership in which the walk found them.
	epoch uint64
	// since is from when on the oldest of the tasks should have been gone.
	since map[finishedPart]time.Time
}

// begin keeps what is known of the parts in line, where a round begins. A part that is
// not in line has no finished tasks any more.
func (b *retentionBehind) begin(epoch uint64, line []finishedPart) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.since == nil || b.epoch != epoch {
		b.epoch, b.since = epoch, map[finishedPart]time.Time{}
	}
	if len(b.since) == 0 {
		return
	}
	listed := make(map[finishedPart]bool, len(line))
	for _, part := range line {
		listed[part] = true
	}
	maps.DeleteFunc(b.since, func(part finishedPart, _ time.Time) bool { return !listed[part] })
}

func (b *retentionBehind) found(part finishedPart, since time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.since[part] = since
}

func (b *retentionBehind) caughtUp(part finishedPart) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.since, part)
}

// RetentionBehind returns how long ago the oldest finished task of the shard should have
// been removed, as far as the walk over them has seen. It is zero when no such task is
// left, and on a node that does not lead the shard.
func (d *DB) RetentionBehind(now time.Time) time.Duration {
	if d.RequireWriteLeader() != nil {
		return 0
	}
	epoch := d.leadershipEpoch()
	d.behind.mu.Lock()
	defer d.behind.mu.Unlock()
	behind := time.Duration(0)
	if d.behind.epoch == epoch {
		for _, since := range d.behind.since {
			behind = max(behind, now.Sub(since))
		}
	}
	return behind
}
