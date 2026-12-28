package pebble

import (
	"container/list"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// queueActivity is where the claims that found nothing wait for one shard. A
// queue here is one (command, tenant).
//
// DB.NoteQueueActivity says that a claim of a queue may succeed. It wakes the
// claim that has slept longest, unless one is on its way to the queue already.
// A claim that takes a task and leaves others wakes the next one
// (TaskRepository.passOn). A burst therefore wakes claims one after another
// for as long as there is work, a task costs one claim attempt however many
// claims wait, and under load the claims that are awake take the tasks while
// the others sleep on.
//
// A wake-up reserves nothing: the claim looks at its queues like any other.
// What has to hold is that no claim sleeps while its queue has a task nobody
// is on the way to:
//
//   - A claim goes to sleep only if its queues had no activity since it began
//     to look at them (sleep compares queuePlace.seen).
//   - A woken claim counts as on its way until just before it looks (rise), so
//     it sees every task whose publisher relied on it.
//   - A woken claim that does not get to its queue, because it found a task
//     elsewhere, failed or lost its caller, passes the wake-up on
//     (claimWaiter.Close).
//   - A claim attempt that stops before it has seen the whole queue says so
//     (TaskRepository.signalUnseen).
//
// It lives on DB, like the lease table, because tasks become claimable
// through the task repository, the result repository and the reaper alike.
//
// The zero value is ready to use. Lock order: TaskRepository.dispatchMu, then
// mu.
type queueActivity struct {
	// waiting counts the places of all claims. Publishers read it without
	// mu: activity on a shard nobody waits for costs one atomic load.
	waiting atomic.Int64

	mu     sync.Mutex
	queues map[queueRef]*waitedQueue // only the queues a claim waits for
}

// queueRef names one queue the way its storage keys spell it, so a publisher
// and a waiting claim mean the same queue whatever case the command came in.
type queueRef struct {
	cmd    domain.Command
	tenant string
}

func refOf(cmd domain.Command, tenantID string) queueRef {
	return queueRef{cmd: domain.Command(cmdSeg(cmd)), tenant: tenantSeg(tenantID)}
}

// tenantID returns the tenant as a task has it.
func (ref queueRef) tenantID() string {
	if ref.tenant == emptyTenant {
		return ""
	}
	return ref.tenant
}

// name spells the queue in one word: <tenant>/<cmd>. The command comes last because
// an old one may contain a '/', which a tenant never does.
func (ref queueRef) name() string { return ref.tenant + "/" + string(ref.cmd) }

// refOfName returns the queue with a name, and false for what is no name.
func refOfName(name string) (queueRef, bool) {
	tenant, cmd, ok := strings.Cut(name, "/")
	return queueRef{cmd: domain.Command(cmd), tenant: tenant}, ok
}

// waitedQueue is a queue at least one claim waits for.
type waitedQueue struct {
	places  int           // claims that look at the queue or sleep
	asleep  list.List     // of *queuePlace, longest asleep first
	waking  int           // claims that were woken for it and have yet to look
	changes uint64        // how often the queue had activity
	alarm   *delayedAlarm // nil when no delayed task is expected
}

// queuePlace is the place of one claim at one queue.
type queuePlace struct {
	repo *TaskRepository
	ref  queueRef
	// wake is the wake-up slot of the claim, shared by all its places.
	wake chan *queuePlace
	// seen is waitedQueue.changes from before the claim last looked.
	seen uint64
	// elem is set while the claim sleeps here. Guarded by queueActivity.mu.
	elem *list.Element
}

// delayedAlarm rings when the earliest delayed task of a queue is due.
type delayedAlarm struct {
	at    time.Time
	timer *time.Timer
}

// NoteQueueActivity says that a claim of (cmd, tenantID) may succeed now. Call
// it for anything that can make that true, once a claim can see the change: a
// task became ready, a lease ended and left room under an in-flight limit, a
// paused queue was resumed, a throttle has a token again.
//
// It wakes one waiting claim, unless one is on its way to the queue already.
// That is enough when several tasks became claimable at once, because a claim
// that takes one and leaves others wakes the next. A call without need is
// harmless: the claim it wakes finds nothing and sleeps again. When nobody
// waits it costs one atomic load.
func (d *DB) NoteQueueActivity(cmd domain.Command, tenantID string) {
	if d.activity.waiting.Load() > 0 {
		d.activity.signal(refOf(cmd, tenantID))
	}
}

// wakeQueue is NoteQueueActivity for a queue that is named already.
func (d *DB) wakeQueue(queue queueRef) {
	if d.activity.waiting.Load() > 0 {
		d.activity.signal(queue)
	}
}

// open adds a place. It reports whether the queue has no alarm yet.
func (a *queueActivity) open(p *queuePlace) bool {
	a.waiting.Add(1)
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[p.ref]
	if q == nil {
		if a.queues == nil {
			a.queues = make(map[queueRef]*waitedQueue)
		}
		q = &waitedQueue{}
		a.queues[p.ref] = q
	}
	q.places++
	p.seen = q.changes
	return q.alarm == nil
}

// sleep puts the claim to sleep at p. It refuses when the queue had activity
// since the claim began to look: that may be a task it missed.
func (a *queueActivity) sleep(p *queuePlace) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[p.ref]
	if q.changes != p.seen {
		return false
	}
	p.elem = q.asleep.PushBack(p)
	return true
}

// rise ends the sleep of the claim at p, before it looks at the queue again.
// arrived says that the claim was woken for this queue and is no longer on
// its way. Like open it reports whether the queue has no alarm.
func (a *queueActivity) rise(p *queuePlace, arrived bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[p.ref]
	if p.elem != nil {
		q.asleep.Remove(p.elem)
		p.elem = nil
	}
	if arrived {
		q.waking--
	}
	p.seen = q.changes
	return q.alarm == nil
}

// close removes a place whose claim is awake.
func (a *queueActivity) close(p *queuePlace) {
	a.mu.Lock()
	q := a.queues[p.ref]
	q.places--
	if q.places == 0 {
		q.stopAlarm()
		delete(a.queues, p.ref)
	}
	a.mu.Unlock()
	a.waiting.Add(-1)
}

// waitedFor reports whether a claim waits for ref.
func (a *queueActivity) waitedFor(ref queueRef) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.queues[ref] != nil
}

// needsWaking reports whether claims sleep at ref and none is on its way.
func (a *queueActivity) needsWaking(ref queueRef) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[ref]
	return q != nil && q.waking == 0 && q.asleep.Len() > 0
}

// signal records activity of ref and wakes a claim unless one is on its way.
func (a *queueActivity) signal(ref queueRef) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if q := a.queues[ref]; q != nil {
		q.changes++
		if q.waking == 0 {
			q.wakeOne()
		}
	}
}

// signalAll wakes every claim that waits on this shard. A change of leader
// uses it: each claim has to find out whether this node still serves it.
func (a *queueActivity) signalAll() {
	if a.waiting.Load() == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, q := range a.queues {
		q.changes++
		for q.wakeOne() {
		}
	}
}

// WakeClaims has every claim that waits on this shard look again whether this node
// still serves it.
func (d *DB) WakeClaims() { d.activity.signalAll() }

// wakeOne wakes the claim that has slept longest and reports whether there was
// one. It passes over a claim that was just woken for another of its queues:
// that claim has yet to look at all of them, this one included.
func (q *waitedQueue) wakeOne() bool {
	for e := q.asleep.Front(); e != nil; e = q.asleep.Front() {
		p, _ := q.asleep.Remove(e).(*queuePlace)
		p.elem = nil
		select {
		case p.wake <- p:
			q.waking++
			return true
		default:
		}
	}
	return false
}

// setAlarm runs ring at the given time, now being the present one. An alarm
// already set for that time or earlier stays, and a queue nobody waits for
// gets none.
func (a *queueActivity) setAlarm(ref queueRef, at, now time.Time, ring func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[ref]
	if q == nil || (q.alarm != nil && !at.Before(q.alarm.at)) {
		return
	}
	q.stopAlarm()
	alarm := &delayedAlarm{at: at}
	alarm.timer = time.AfterFunc(at.Sub(now), func() {
		if a.takeAlarm(ref, alarm) {
			ring()
		}
	})
	q.alarm = alarm
}

// takeAlarm clears an alarm that rang. It reports false when the alarm was
// replaced or the last claim left in the meantime.
func (a *queueActivity) takeAlarm(ref queueRef, alarm *delayedAlarm) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[ref]
	if q == nil || q.alarm != alarm {
		return false
	}
	q.alarm = nil
	return true
}

func (q *waitedQueue) stopAlarm() {
	if q.alarm != nil {
		q.alarm.timer.Stop()
		q.alarm = nil
	}
}
