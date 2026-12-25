package pebble

import (
	"context"
	"slices"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// claimFallback is how long a waiting claim sleeps without activity
	// before it tries again anyway. It bounds what a missed signal, or a
	// change nobody signals such as a jump of the wall clock, can cost.
	claimFallback = 5 * time.Second

	// delayedRecheck is how soon a queue is looked at again after the alarm
	// of a delayed task rang.
	delayedRecheck = 250 * time.Millisecond
)

// ClaimWaiter lets a claim wait for the queues of (commands, tenantID).
func (r *TaskRepository) ClaimWaiter(commands []domain.Command, tenantID string) repository.ClaimWaiter {
	return newClaimWaiter([]*TaskRepository{r}, commands, tenantID)
}

// ClaimWaiter lets a claim wait on every shard, as Claim looks at every shard.
// A shard that another node leads has no activity here until this node becomes
// its leader, which wakes the claim.
func (s *ShardedTaskRepository) ClaimWaiter(commands []domain.Command, tenantID string) repository.ClaimWaiter {
	return newClaimWaiter(s.shards, commands, tenantID)
}

// claimWaiter implements repository.ClaimWaiter over one or more shards. It
// has one place per queue and shard.
type claimWaiter struct {
	places []*queuePlace
	// wake holds one wake-up, the place it came through. One is enough: the
	// attempt that follows looks at every queue of the claim.
	wake chan *queuePlace
	// held are the wake-ups the attempt under way answers: the one that
	// ended the sleep, and one more if it came before the claim was up.
	held []*queuePlace
	// fallback ends a sleep that lasted for interval without activity.
	fallback *time.Timer
	interval time.Duration
}

func newClaimWaiter(shards []*TaskRepository, commands []domain.Command, tenantID string) *claimWaiter {
	w := &claimWaiter{wake: make(chan *queuePlace, 1), interval: shards[0].claimFallback}
	seen := make(map[queueRef]struct{}, len(commands))
	for _, cmd := range commands {
		ref := refOf(cmd, tenantID)
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		for _, r := range shards {
			p := &queuePlace{repo: r, ref: ref, wake: w.wake}
			w.places = append(w.places, p)
			noAlarm := r.db.activity.open(p)
			r.expectDelayed(ref, noAlarm)
		}
	}
	return w
}

// Wait implements repository.ClaimWaiter.
func (w *claimWaiter) Wait(ctx context.Context) bool {
	w.held = w.held[:0] // the attempt they led to took nothing, so nothing was left
	if w.sleep() {
		w.block(ctx)
	}
	w.rise()
	return ctx.Err() == nil
}

// sleep puts the claim to sleep at all its places. It reports false when one
// of the queues had activity since the claim began to look.
func (w *claimWaiter) sleep() bool {
	for _, p := range w.places {
		if !p.repo.db.activity.sleep(p) {
			return false
		}
	}
	return true
}

func (w *claimWaiter) block(ctx context.Context) {
	if w.fallback == nil {
		w.fallback = time.NewTimer(w.interval)
	} else {
		w.fallback.Reset(w.interval)
	}
	select {
	case p := <-w.wake:
		w.held = append(w.held, p)
	case <-w.fallback.C:
	case <-ctx.Done():
	}
}

// rise gets the claim ready to look at its queues again.
func (w *claimWaiter) rise() {
	for _, p := range w.places {
		noAlarm := p.repo.db.activity.rise(p, slices.Contains(w.held, p))
		p.repo.expectDelayed(p.ref, noAlarm)
	}
	// Until it was out of the last queue the claim could be woken, whatever
	// ended its sleep. From here on it cannot, so nothing stays in the slot.
	select {
	case p := <-w.wake:
		w.held = append(w.held, p)
		p.repo.db.activity.rise(p, true)
	default:
	}
}

// Close implements repository.ClaimWaiter.
func (w *claimWaiter) Close() {
	if w.fallback != nil {
		w.fallback.Stop()
	}
	for _, p := range w.places {
		p.repo.db.activity.close(p)
	}
	for _, woken := range w.held {
		// Whether this claim got as far as the queue it was woken for is
		// not known here. If tasks are left in it, somebody has to come. They
		// may be in another shard than the one that woke it: the shards share
		// their caps, so a lease that ends in one makes room for all.
		for _, p := range w.places {
			if p.ref == woken.ref {
				p.repo.passOn(p.ref.cmd, p.ref.tenant)
			}
		}
	}
}

// passOn wakes a sleeping claim for the tasks a claim leaves ready in (cmd,
// tenantID), unless one is on its way to them.
func (r *TaskRepository) passOn(cmd domain.Command, tenantID string) {
	if r.db.activity.waiting.Load() == 0 {
		return
	}
	ref := refOf(cmd, tenantID)
	if r.db.activity.needsWaking(ref) && r.readyPriorities(cmd, tenantID) != 0 {
		r.db.activity.signal(ref)
	}
}

// signalUnseen reports the queues of a claim attempt that took nothing and
// stopped before it had seen all of them, on stale hints for example. The
// claim itself, if it waits, then goes on instead of sleeping in front of the
// tasks behind the point where it stopped.
func (r *TaskRepository) signalUnseen(commands []domain.Command, tenantID string) {
	if r.db.activity.waiting.Load() == 0 {
		return
	}
	for _, cmd := range commands {
		if r.readyPriorities(cmd, tenantID) != 0 {
			r.db.activity.signal(refOf(cmd, tenantID))
		}
	}
}

// expectDelayed sets the alarm of a queue a claim is about to look at, if the
// queue has none and holds delayed tasks. The alarm belongs to the queue and
// not to the claim: with one per claim, every waiting claim would wake for the
// same task, and would have to be told of each earlier one.
func (r *TaskRepository) expectDelayed(ref queueRef, noAlarm bool) {
	if noAlarm && r.delayedCounter(ref.cmd, ref.tenant).Load() > 0 {
		r.watchDelayed(ref)
	}
}

// watchDelayed sets the alarm of ref for its earliest delayed task.
func (r *TaskRepository) watchDelayed(ref queueRef) {
	if due, ok := r.earliestDelayed(ref); ok {
		r.setDelayedAlarm(ref, due)
	}
}

func (r *TaskRepository) setDelayedAlarm(ref queueRef, at time.Time) {
	r.db.activity.setAlarm(ref, at, r.now(), func() { r.delayedDue(ref) })
}

// delayedDue runs when the alarm of ref rings. The claim it wakes moves the
// due tasks to the ready queue and takes one. The queue is then looked at
// again shortly: normally the due tasks are gone and the alarm is set for the
// next one, and if the woken claim went away first, another is woken.
func (r *TaskRepository) delayedDue(ref queueRef) {
	due, ok := r.earliestDelayed(ref)
	if !ok || r.db.RequireWriteLeader() != nil {
		// Nothing is delayed, or another node serves the queue. A claim that
		// still waits when this node becomes the leader is woken then and
		// sets the alarm again.
		return
	}
	if now := r.now(); !due.After(now) {
		r.db.activity.signal(ref)
		due = now.Add(r.delayedRecheck)
	}
	r.setDelayedAlarm(ref, due)
}

// earliestDelayed returns when the first delayed task of ref is due. It runs
// when an alarm rings and when a claim gets up because its caller went away.
// Shutdown waits for neither, so it leaves a store that is closing alone.
func (r *TaskRepository) earliestDelayed(ref queueRef) (due time.Time, ok bool) {
	r.db.runOpen(func() { due, ok = r.readEarliestDelayed(ref) })
	return due, ok
}

func (r *TaskRepository) readEarliestDelayed(ref queueRef) (due time.Time, ok bool) {
	delayed := r.db.entriesOf(ref.cmd, ref.tenant, domain.QueueStateDelayed)
	lower, upper := delayed.bounds()
	err := delayed.each(lower, upper, func(first queuekey.Entry) bool {
		var score int64
		score, ok = storedInt64(first.Order)
		due = time.Unix(score, 0)
		return false
	})
	return due, ok && err == nil
}
