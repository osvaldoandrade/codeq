package pebble

import (
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// InFlight counts the tasks that workers hold, per queue and per tenant, and
// turns a claim away when one more would pass a cap (ADR 0021). It also keeps
// the throttle of each queue, which a claim has to pass in the same step.
//
// It counts places. A claim takes a place in the same step that compares the
// count with the caps, before it takes a hint, so claims that run side by side
// cannot pass a cap together. Once the claim has committed, its place belongs
// to the lease of the task and is given up when the lease leaves the lease
// table. A claim that finds no task behind its hint gives the place up itself.
//
// Nothing of this is stored. The places of the leases follow the lease table,
// which a restart and a new leader rebuild from the tasks in progress, so a cap
// holds across both.
//
// A claim that was turned away treats its queue as empty and sleeps, and
// nobody polls for it. That it was turned away is noted under the lock that
// guards the counts, so whoever gives up the next place sees it and wakes a
// claim for the queue. Without the note every settled task would wake a claim,
// also in the queues that have no cap.
//
// The shards of a server share one InFlight. A cap is therefore exact while one
// node leads every shard; when several nodes lead, each keeps the cap over the
// shards it leads.
type InFlight struct {
	// tenantMax caps the places of one tenant over all its queues; zero is no
	// cap, and then tenants are not counted.
	tenantMax int
	// wake wakes a claim that waits for a queue. It runs without mu. now is
	// time.Now outside of tests. Both are set before the first use.
	wake func(queueRef)
	now  func() time.Time

	// mu is taken last, inside TaskRepository.dispatchMu and leaseTable.mu.
	mu      sync.Mutex
	queues  map[queueRef]*queueLoad
	tenants map[string]*tenantLoad
	// tidyAt is the number of queues at which the idle ones are dropped.
	tidyAt int
}

// queueLoad is what InFlight knows about one queue. Guarded by InFlight.mu.
type queueLoad struct {
	queue  queueRef
	tenant *tenantLoad // nil without a cap per tenant
	places int
	// turnedAway says that the cap of the queue turned a claim away since the
	// last place was given up.
	turnedAway bool
	throttle   *throttle // nil without a rate
	gauge      prometheus.Gauge
}

// tenantLoad is what InFlight knows about one tenant. Guarded by InFlight.mu.
type tenantLoad struct {
	places int
	// turnedAway holds the queues in which the cap of the tenant turned a
	// claim away since the tenant last gave up a place.
	turnedAway map[queueRef]struct{}
}

// refusal says which limit turned a claim away.
type refusal int

const (
	notRefused refusal = iota
	overCap
	outOfTokens
)

// tidyQueues is the smallest number of queues InFlight tidies up at. Below it
// the counters of idle queues cost less than making them again for each task.
const tidyQueues = 1024

// NewInFlight returns the counters of one server, whose tenants may each hold
// at most tenantMax tasks at once; zero is no cap.
func NewInFlight(tenantMax int) *InFlight {
	return &InFlight{
		tenantMax: tenantMax,
		wake:      func(queueRef) {},
		now:       time.Now,
		queues:    make(map[queueRef]*queueLoad),
		tenants:   make(map[string]*tenantLoad),
		tidyAt:    tidyQueues,
	}
}

// ShareInFlight makes the store count its leases in f, together with the other
// shards of the server. Like AttachReplicator it runs before the store has a
// repository.
//
// Claims are woken through the store that came last. Any of them will do,
// because a claim waits on every shard, and one that goes away again passes the
// wake-up on in all of them.
func (d *DB) ShareInFlight(f *InFlight) {
	f.wake = d.wakeQueue
	d.Leases.inFlight = f
}

// take takes a place for a claim, and a token when the queue has a rate. It
// returns nil when a limit turns the claim away. command is the queue as the
// claim spells it, for the metric.
func (f *InFlight) take(command domain.Command, lim dispatchLimits) (*queueLoad, refusal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.loadLocked(command, lim.queue)
	if refused := f.refusalLocked(q, lim); refused != notRefused {
		return nil, refused
	}
	if q.throttle != nil {
		q.throttle.bucket.Take(f.now())
	}
	q.enterLocked()
	return q, notRefused
}

// refuses reports whether take would turn a claim away now, and why.
func (f *InFlight) refuses(command domain.Command, lim dispatchLimits) refusal {
	if !lim.restrict() {
		return notRefused
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refusalLocked(f.loadLocked(command, lim.queue), lim)
}

// add counts a lease that exists already, whatever the limits say.
func (f *InFlight) add(command domain.Command, queue queueRef) *queueLoad {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.loadLocked(command, queue)
	q.enterLocked()
	return q
}

// giveUp gives back the place of a lease that ended, and wakes the claims that
// were turned away for want of it. It does nothing without a place.
func (f *InFlight) giveUp(q *queueLoad) {
	if q == nil {
		return
	}
	f.mu.Lock()
	room := q.leaveLocked()
	f.mu.Unlock()
	f.wakeAll(room)
}

// cancel gives back a place that led to no task, and the token with it: nothing
// was delivered.
func (f *InFlight) cancel(q *queueLoad) {
	if q == nil {
		return
	}
	f.mu.Lock()
	room := q.leaveLocked()
	if f.returnTokenLocked(q) {
		room = append(room, q.queue)
	}
	f.mu.Unlock()
	f.wakeAll(room)
}

func (f *InFlight) wakeAll(queues []queueRef) {
	for _, queue := range queues {
		f.wake(queue)
	}
}

// queueUsage is how much of its limits a queue uses.
type queueUsage struct {
	places       int
	tenantPlaces int // counted only with a cap per tenant
	outOfTokens  bool
}

func (f *InFlight) usage(queue queueRef) queueUsage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var u queueUsage
	if q := f.queues[queue]; q != nil {
		u.places = q.places
		u.outOfTokens = q.throttle != nil && q.throttle.bucket.Wait(f.now()) > 0
	}
	if t := f.tenants[queue.tenant]; t != nil {
		u.tenantPlaces = t.places
	}
	return u
}

// refusalLocked reports which limit leaves no room for one more task, and sees
// to it that a claim is woken when there is. The caller holds InFlight.mu.
func (f *InFlight) refusalLocked(q *queueLoad, lim dispatchLimits) refusal {
	switch {
	case lim.maxInFlight > 0 && q.places >= lim.maxInFlight:
		q.turnedAway = true
		return overCap
	case lim.tenantMaxInFlight > 0 && q.tenant != nil && q.tenant.places >= lim.tenantMaxInFlight:
		q.tenant.turnedAway[q.queue] = struct{}{}
		return overCap
	case !f.hasTokenLocked(q, lim):
		return outOfTokens
	}
	return notRefused
}

func (q *queueLoad) enterLocked() {
	q.places++
	q.gauge.Inc()
	if q.tenant != nil {
		q.tenant.places++
	}
}

// leaveLocked gives up a place and returns the queues in which a claim that was
// turned away may succeed now.
func (q *queueLoad) leaveLocked() []queueRef {
	q.places--
	q.gauge.Dec()
	var room []queueRef
	if q.turnedAway {
		q.turnedAway = false
		room = append(room, q.queue)
	}
	if t := q.tenant; t != nil {
		t.places--
		// One place is free, and which of the queues still has a task for it
		// is not known here. The claims that come too late are turned away
		// again.
		for queue := range t.turnedAway {
			room = append(room, queue)
		}
		clear(t.turnedAway)
	}
	return room
}

// loadLocked returns the counters of a queue. They stay when the last task
// leaves, because the next one follows soon in a queue that is in use.
func (f *InFlight) loadLocked(command domain.Command, queue queueRef) *queueLoad {
	if q := f.queues[queue]; q != nil {
		return q
	}
	if len(f.queues) >= f.tidyAt {
		f.dropIdleLocked()
	}
	// The names can be pieces of a decoded task, which the counters would hold
	// in memory with its payload.
	queue = queueRef{cmd: domain.Command(strings.Clone(string(queue.cmd))), tenant: strings.Clone(queue.tenant)}
	q := &queueLoad{queue: queue, gauge: metrics.QueueInFlight.WithLabelValues(strings.Clone(string(command)))}
	if f.tenantMax > 0 {
		if q.tenant = f.tenants[queue.tenant]; q.tenant == nil {
			q.tenant = &tenantLoad{turnedAway: make(map[queueRef]struct{})}
			f.tenants[queue.tenant] = q.tenant
		}
	}
	f.queues[queue] = q
	return q
}

// dropIdleLocked drops the counters of every queue without a task, unless its
// tokens still have to come back: a new bucket would be full. It runs when the
// number of queues has doubled since it ran last: the memory follows the queues
// in use, and one queue more costs the same on average however many there are.
func (f *InFlight) dropIdleLocked() {
	now := f.now()
	clear(f.tenants)
	for queue, q := range f.queues {
		if q.places == 0 && (q.throttle == nil || q.throttle.bucket.Full(now)) {
			delete(f.queues, queue)
		} else if q.tenant != nil {
			// Whoever holds a place counts in this one, so it has to stay.
			f.tenants[queue.tenant] = q.tenant
		}
	}
	f.tidyAt = max(tidyQueues, 2*len(f.queues))
}
