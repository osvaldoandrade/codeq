// Package callbacks delivers the callbacks that the server owes (ADR 0026) and
// answers for those that wait or were given up.
//
// The callbacks of a shard lie in its outbox. Each shard has a Courier on every
// node, and the one on the node that leads the shard delivers.
package callbacks

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/backoff"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
)

const (
	// perTurn is how many callbacks of a lane the courier reads at a time.
	perTurn = 8
	// followerPause is how often a node looks whether it leads by now.
	followerPause = 500 * time.Millisecond
	// leadTimeout bounds the wait for what the leaders before have committed.
	leadTimeout = 2 * time.Second
	// failurePause is how long the courier leaves a store alone that failed. An
	// outcome that cannot be stored waits twice as long every time, up to
	// maxFailurePause.
	failurePause    = time.Second
	maxFailurePause = 30 * time.Second
	// commitTimeout bounds the wait for the commit of an outcome.
	commitTimeout = 10 * time.Second
	// sweepEvery is how often the courier looks into the store for callbacks
	// that nobody has announced, sweepPage how many lanes it reads at a time,
	// and sweepShare how much longer than a sweep the pause after it is at
	// least.
	sweepEvery = 30 * time.Second
	sweepPage  = 256
	sweepShare = 20
	// grace is how long the deliveries in progress may go on when the server
	// stops. One that is cut short is made again, but its receiver may have
	// the callback already.
	grace = 3 * time.Second
)

// Outbox holds the callbacks of a shard. The store has the details.
type Outbox interface {
	// OnOwed has note called for every callback that becomes due, after its
	// commit. note must not wait.
	OnOwed(note func(lane callback.Lane, dueAt time.Time))
	// Leadership names the leadership in which this node delivers. It fails on
	// a node that does not lead, and waits until a new leader has what the ones
	// before have committed. Leads reports whether that leadership lasts.
	Leadership(ctx context.Context) (uint64, error)
	Leads(leadership uint64) bool
	// Lanes returns the lanes behind after that have a pending callback, with
	// the time at which the first one is due, and whether there are more.
	Lanes(after callback.Lane, limit int) (lanes []callback.LaneDue, more bool, err error)
	// Due returns the callbacks of a lane that are due between from and now,
	// without those that skip knows, and when the first one behind them is due.
	Due(lane callback.Lane, from, now time.Time, limit int, skip func(eventID string) bool) (owed []callback.Owed, next time.Time, err error)
	// Delivered, Postpone and GiveUp store the outcome of an attempt at d. They
	// report false when d is not as it was before the attempt.
	Delivered(ctx context.Context, d callback.Delivery) (settled bool, err error)
	Postpone(ctx context.Context, d, next callback.Delivery) (settled bool, err error)
	GiveUp(ctx context.Context, d, given callback.Delivery) (settled, kept bool, err error)
}

// Sender makes one attempt to deliver a callback. It returns nil when the receiver
// has it.
type Sender interface {
	Send(ctx context.Context, owed callback.Owed) *callback.Failure
}

// Options say how a Courier works. A duration that is not positive stands for its
// default. With the defaults a receiver has a day to take a callback.
type Options struct {
	Policy callback.Policy
	// BaseDelay and MaxDelay bound the pause after a failed attempt, which
	// doubles with each one.
	BaseDelay, MaxDelay time.Duration
	// Limiter and Bucket bound the attempts to deliver to one URL.
	Limiter ratelimit.Limiter
	Bucket  ratelimit.Bucket
	// WaitUntil ends when a server that stops waits no longer for the receivers. Without
	// it they have their time.
	WaitUntil context.Context
	Logger    *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.Policy.Window <= 0 {
		o.Policy.Window = 24 * time.Hour
	}
	if o.BaseDelay <= 0 {
		o.BaseDelay = 2 * time.Second
	}
	if o.MaxDelay <= 0 {
		o.MaxDelay = 30 * time.Minute
	}
	if o.WaitUntil == nil {
		o.WaitUntil = context.Background()
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// pause returns how long a callback waits after the given number of failed attempts
// in a row and one more. Half of it is left to chance, so that the callbacks that a
// receiver has missed at once do not come back at once.
func (o Options) pause(failed int) time.Duration {
	// The function counts in whole units, whatever they are.
	units := backoff.Compute("exp_equal_jitter", int(o.BaseDelay.Milliseconds()), int(o.MaxDelay.Milliseconds()), failed, nil)
	return time.Duration(units) * time.Millisecond
}

// Courier delivers the callbacks of one shard while this node leads it.
type Courier struct {
	outbox Outbox
	sender Sender
	slots  *Slots
	opts   Options

	// wake is told when there is news or a slot is free.
	wake chan struct{}
	mu   sync.Mutex
	news news

	deliveries sync.WaitGroup

	// What follows belongs to the loop.
	leading    bool
	leadership uint64
	agenda     *agenda
	inProgress map[string]struct{} // by event ID
	sweep      sweep
}

// news is what others tell the loop.
type news struct {
	// due are the lanes with a callback that has become due, and since when.
	due map[callback.Lane]time.Time
	// ended are the events whose delivery is no longer in progress.
	ended []string
	// missed is set when due had no room for a lane.
	missed bool
}

// sweep is where the courier is in its search through the store.
type sweep struct {
	at    time.Time // when it goes on
	began time.Time
	after callback.Lane
}

// NewCourier returns the courier of an outbox. All the couriers of a node share
// slots.
func NewCourier(outbox Outbox, sender Sender, slots *Slots, opts Options) *Courier {
	c := &Courier{
		outbox: outbox, sender: sender, slots: slots, opts: opts.withDefaults(), wake: make(chan struct{}, 1),
		news: news{due: map[callback.Lane]time.Time{}}, agenda: newAgenda(), inProgress: map[string]struct{}{},
	}
	slots.onFreed(c.nudge)
	outbox.OnOwed(func(lane callback.Lane, dueAt time.Time) { c.note(lane, dueAt, "") })
	return c
}

// Start delivers until ctx is done. wait returns when nothing is in progress any
// more, and has to return before the store is closed.
func (c *Courier) Start(ctx context.Context) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() {
		sending, stop := context.WithCancel(context.WithoutCancel(ctx))
		defer stop()
		c.run(ctx, sending)
		cut := time.AfterFunc(grace, stop)
		defer cut.Stop()
		defer context.AfterFunc(c.opts.WaitUntil, stop)()
		c.deliveries.Wait()
	})
	return loop.Wait
}

func (c *Courier) run(ctx, sending context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-c.wake:
		case <-timer.C:
		}
		if ctx.Err() != nil { // also when there is news as well
			return
		}
		timer.Reset(c.round(ctx, sending))
	}
}

// nudge makes the loop go through another round.
func (c *Courier) nudge() {
	select {
	case c.wake <- struct{}{}:
	default: // it will, and sees everything then
	}
}

// note tells the loop that a callback of lane is due at the given time, unless
// that is the zero time, and that the delivery of an event has ended.
func (c *Courier) note(lane callback.Lane, dueAt time.Time, ended string) {
	c.mu.Lock()
	if ended != "" {
		c.news.ended = append(c.news.ended, ended)
	}
	if known, ok := c.news.due[lane]; !dueAt.IsZero() && (!ok || dueAt.Before(known)) {
		if ok || len(c.news.due) < maxLanes {
			c.news.due[lane] = dueAt
		} else {
			c.news.missed = true
		}
	}
	c.mu.Unlock()
	c.nudge()
}

// round does what there is to do now and returns when there may be more.
func (c *Courier) round(ctx, sending context.Context) (pause time.Duration) {
	c.mu.Lock()
	heard := c.news
	c.news = news{due: map[callback.Lane]time.Time{}}
	c.mu.Unlock()
	for _, id := range heard.ended {
		delete(c.inProgress, id)
	}
	if !c.leads(ctx) {
		return followerPause // a new leadership looks for everything itself
	}
	c.agenda.missed = c.agenda.missed || heard.missed
	for lane, dueAt := range heard.due {
		c.agenda.add(callback.LaneDue{Lane: lane, DueAt: dueAt})
	}
	if err := c.look(); err != nil {
		return c.failed("look for callbacks", err)
	}
	for !c.slots.full() {
		l, n := c.agenda.next(time.Now(), func(destination string) int { return c.slots.take(destination, perTurn) })
		if l == nil {
			break
		}
		if err := c.serve(sending, l, n); err != nil {
			return c.failed("read the callbacks that are due", err)
		}
	}
	return c.untilNext()
}

// leads reports whether this node delivers. At the beginning of a leadership it
// forgets what it knew and looks into the store.
func (c *Courier) leads(ctx context.Context) bool {
	if c.leading && c.outbox.Leads(c.leadership) {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, leadTimeout)
	defer cancel()
	leadership, err := c.outbox.Leadership(ctx)
	c.leading, c.leadership = err == nil, leadership
	c.agenda, c.sweep = newAgenda(), sweep{}
	return c.leading
}

func (c *Courier) failed(what string, err error) time.Duration {
	c.opts.Logger.Warn("the courier of the callbacks has to wait", "event", "codeq_callback_courier_failed", "what", what, "err", err)
	return failurePause
}

// look goes on with the sweep when it is time. A sweep finds the callbacks that
// nobody has announced: all of them at the beginning of a leadership, and later
// one whose commit was reported as failed and took effect after all. It also finds
// those of the lanes that had no room in the agenda, once there is some.
func (c *Courier) look() error {
	now := time.Now()
	if now.Before(c.sweep.at) && (!c.agenda.missed || c.agenda.lanes > maxLanes/2) {
		return nil
	}
	if c.sweep.after == (callback.Lane{}) {
		c.sweep.began, c.agenda.missed = now, false
	}
	lanes, more, err := c.outbox.Lanes(c.sweep.after, sweepPage)
	if err != nil {
		return err
	}
	for _, l := range lanes {
		c.agenda.add(l)
	}
	if more {
		c.sweep.at, c.sweep.after = now, lanes[len(lanes)-1].Lane
		return nil
	}
	now = time.Now()
	c.sweep = sweep{at: now.Add(max(sweepEvery, sweepShare*now.Sub(c.sweep.began)))}
	return nil
}

// untilNext returns how long nothing is due, as far as the courier knows. What
// waits for a slot only does not count: the loop is woken when one is free.
func (c *Courier) untilNext() time.Duration {
	now, next := time.Now(), c.sweep.at
	if at := c.agenda.readyAfter(now); !at.IsZero() && at.Before(next) {
		next = at
	}
	return max(0, next.Sub(now))
}

// serve starts the deliveries of a lane whose turn it is, for which n slots are
// taken.
func (c *Courier) serve(ctx context.Context, l *lane, n int) error {
	now := time.Now()
	owed, next, err := c.outbox.Due(l.Lane, l.from, now, n, func(id string) bool {
		_, known := c.inProgress[id]
		return known
	})
	started := 0
	for _, o := range owed {
		if wait := c.throttled(ctx, o); wait > 0 {
			next, l.hold = o.DueAt, now.Add(wait)
			break
		}
		c.start(ctx, o)
		started++
	}
	c.slots.giveBack(l.Destination, n-started)
	if err != nil {
		return err
	}
	if l.from = next; next.IsZero() {
		c.agenda.drop(l)
	}
	return nil
}

// throttled returns how long the rate limit of webhooks makes a callback wait.
// Those behind it in its lane, which go to the same server, wait as well.
func (c *Courier) throttled(ctx context.Context, owed callback.Owed) time.Duration {
	if c.opts.Limiter == nil || !c.opts.Bucket.Enabled() {
		return 0
	}
	decision, err := c.opts.Limiter.Allow(ctx, "webhook", owed.Webhook, c.opts.Bucket)
	if err != nil || decision.Allowed { // a limit that cannot be asked does not hold
		return 0
	}
	metrics.RateLimitHitsTotal.WithLabelValues("webhook", kind).Inc()
	return max(decision.RetryAfter, time.Millisecond)
}

// start makes an attempt in the background.
func (c *Courier) start(ctx context.Context, owed callback.Owed) {
	leadership := c.leadership
	c.inProgress[owed.ID] = struct{}{}
	c.deliveries.Go(func() {
		lane := owed.Lane()
		dueAt := c.deliver(ctx, leadership, lane.Destination, owed)
		c.slots.giveBack(lane.Destination, 1)
		c.note(lane, dueAt, owed.ID)
	})
}

// deliver makes one attempt and stores what came of it. It returns when the
// callback is due again, or the zero time when it is not.
//
// Between the last look at the leadership and the next leader there is a moment in
// which two nodes may send the same callback. The receiver knows it by its ID.
func (c *Courier) deliver(ctx context.Context, leadership uint64, destination string, owed callback.Owed) time.Time {
	began := time.Now()
	if c.opts.Policy.Late(owed.Delivery, c.slots.silentAt(destination)) {
		// The last attempt to reach the receiver began after the window of this
		// callback, and nobody answered. To wait once more for each of those that
		// lie here would take days.
		given := owed.Delivery
		given.LastError = "the receiver did not answer in time"
		return c.giveUp(ctx, leadership, owed.Delivery, given)
	}
	if !c.outbox.Leads(leadership) {
		return owed.DueAt
	}
	failure := c.sender.Send(ctx, owed)
	if failure != nil && ctx.Err() != nil {
		return owed.DueAt // the server stops, which says nothing about the receiver
	}
	c.count(destination, began, failure)
	if failure == nil {
		return c.arrived(ctx, leadership, owed.Delivery)
	}
	next, again := c.opts.Policy.After(owed.Delivery, failure, time.Now(), c.opts.pause(owed.RoundAttempts))
	if !again {
		return c.giveUp(ctx, leadership, owed.Delivery, next)
	}
	c.commit(ctx, leadership, owed.Delivery, func(ctx context.Context) error {
		_, err := c.outbox.Postpone(ctx, owed.Delivery, next)
		return err
	})
	return next.DueAt
}

// count notes the outcome of an attempt.
func (c *Courier) count(destination string, began time.Time, failure *callback.Failure) {
	outcome := attemptDelivered
	switch {
	case failure == nil:
		c.slots.learn(destination, true, began)
	case failure.Answered:
		outcome = attemptRejected
		c.slots.learn(destination, true, began)
	case failure.Final:
		outcome = attemptRefused // it has not left the node, so the receiver is as before
	default:
		outcome = attemptUnanswered
		c.slots.learn(destination, false, began)
	}
	metrics.CallbackAttempts.WithLabelValues(outcome).Inc()
}

// arrived removes a callback that its receiver has.
func (c *Courier) arrived(ctx context.Context, leadership uint64, d callback.Delivery) time.Time {
	settled := false
	stored := c.commit(ctx, leadership, d, func(ctx context.Context) (err error) {
		settled, err = c.outbox.Delivered(ctx, d)
		return err
	})
	if !stored {
		return d.DueAt
	}
	if settled {
		metrics.WebhookDeliveriesTotal.WithLabelValues(kind, metrics.Command(d.Command), "success").Inc()
	}
	return time.Time{}
}

// giveUp ends the attempts to deliver a callback.
func (c *Courier) giveUp(ctx context.Context, leadership uint64, d, given callback.Delivery) time.Time {
	settled, kept := false, false
	stored := c.commit(ctx, leadership, d, func(ctx context.Context) (err error) {
		settled, kept, err = c.outbox.GiveUp(ctx, d, given)
		return err
	})
	if !stored {
		return d.DueAt
	}
	if settled {
		metrics.WebhookDeliveriesTotal.WithLabelValues(kind, metrics.Command(d.Command), "failure").Inc()
		c.opts.Logger.Warn("a callback was given up", "event", "codeq_callback_given_up", "id", d.ID, "type", d.Type,
			"task", d.TaskID, "command", d.Command, "tenant", d.TenantID, "receiver", callback.Destination(d.Webhook),
			"attempts", given.Attempts, "reason", given.LastError, "kept", kept)
	}
	return time.Time{}
}

// commit repeats store until it works, and reports false when this node does not
// lead any more or the server stops. The receiver may have the callback by now, so
// it is better to wait for the store than to send it again.
func (c *Courier) commit(ctx context.Context, leadership uint64, d callback.Delivery, store func(context.Context) error) bool {
	for pause := failurePause; ; pause = min(2*pause, maxFailurePause) {
		attempt, cancel := context.WithTimeout(ctx, commitTimeout)
		err := store(attempt)
		cancel()
		if err == nil {
			return true
		}
		if !c.outbox.Leads(leadership) {
			return false // the next leader sends it again
		}
		c.opts.Logger.Warn("the outcome of a callback was not stored", "event", "codeq_callback_not_settled", "id", d.ID, "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pause):
		}
	}
}
