package callbacks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
)

// memOutbox is an outbox in memory.
type memOutbox struct {
	mu sync.Mutex
	// owed holds the callbacks that are pending, in the order in which they are
	// due.
	owed   map[callback.Lane][]callback.Owed
	failed map[string]callback.Delivery
	// epoch is the leadership of the node, and 0 while it does not lead.
	epoch uint64
	note  func(callback.Lane, time.Time)
	// broken fails every read and every commit, and fails counts how often.
	broken error
	fails  int
	// bodies is the most callbacks that one read has returned.
	bodies int
	// meanwhile happens once, during the next read that returns a callback. The
	// store is locked then.
	meanwhile func()
}

func newMemOutbox() *memOutbox {
	return &memOutbox{owed: map[callback.Lane][]callback.Owed{}, failed: map[string]callback.Delivery{}, epoch: 1}
}

var errOutboxFollows = errors.New("not the leader")

func (o *memOutbox) OnOwed(note func(callback.Lane, time.Time)) { o.note = note }

func (o *memOutbox) Leadership(context.Context) (uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.epoch == 0 {
		return 0, errOutboxFollows
	}
	return o.epoch, nil
}

func (o *memOutbox) Leads(leadership uint64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.epoch != 0 && o.epoch == leadership
}

// lead makes the node lead in the given leadership, or not at all in 0.
func (o *memOutbox) lead(epoch uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.epoch = epoch
}

func (o *memOutbox) breakWith(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.broken = err
}

// works reports whether the store does. The caller holds the lock.
func (o *memOutbox) works() error {
	if o.broken != nil {
		o.fails++
	}
	return o.broken
}

func (o *memOutbox) Lanes(after callback.Lane, limit int) (lanes []callback.LaneDue, more bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.works(); err != nil {
		return nil, false, err
	}
	for lane, owed := range o.owed {
		if compareLanes(lane, after) > 0 && len(owed) > 0 {
			lanes = append(lanes, callback.LaneDue{Lane: lane, DueAt: owed[0].DueAt})
		}
	}
	slices.SortFunc(lanes, func(a, b callback.LaneDue) int { return compareLanes(a.Lane, b.Lane) })
	return lanes[:min(limit, len(lanes))], len(lanes) > limit, nil
}

func compareLanes(a, b callback.Lane) int {
	return cmp.Or(strings.Compare(a.TenantID, b.TenantID), strings.Compare(a.Destination, b.Destination))
}

func compareOwed(a, b callback.Owed) int {
	return cmp.Or(a.DueAt.Compare(b.DueAt), strings.Compare(a.ID, b.ID))
}

func (o *memOutbox) Due(lane callback.Lane, from, now time.Time, limit int, skip func(string) bool) (owed []callback.Owed, next time.Time, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.works(); err != nil {
		return nil, next, err
	}
	begin, _ := slices.BinarySearchFunc(o.owed[lane], callback.Owed{Delivery: callback.Delivery{DueAt: from}}, compareOwed)
	for _, d := range o.owed[lane][begin:] {
		if skip(d.ID) {
			continue
		}
		if len(owed) == limit || d.DueAt.After(now) {
			next = d.DueAt
			break
		}
		owed = append(owed, d)
	}
	o.bodies = max(o.bodies, len(owed))
	if happens := o.meanwhile; happens != nil && len(owed) > 0 {
		o.meanwhile = nil
		happens()
	}
	return owed, next, nil
}

// put adds a callback to those that are pending. The caller holds the lock.
func (o *memOutbox) put(d callback.Delivery) {
	owed := callback.Owed{Delivery: d, Body: []byte(d.ID)}
	at, _ := slices.BinarySearchFunc(o.owed[d.Lane()], owed, compareOwed)
	o.owed[d.Lane()] = slices.Insert(o.owed[d.Lane()], at, owed)
}

// settle removes d from the callbacks that are pending if it is there as it was.
// The caller holds the lock.
func (o *memOutbox) settle(d callback.Delivery) (bool, error) {
	if err := o.works(); err != nil {
		return false, err
	}
	if o.epoch == 0 {
		return false, errOutboxFollows
	}
	at, there := slices.BinarySearchFunc(o.owed[d.Lane()], callback.Owed{Delivery: d}, compareOwed)
	if !there || o.owed[d.Lane()][at].Attempts != d.Attempts {
		return false, nil
	}
	o.owed[d.Lane()] = slices.Delete(o.owed[d.Lane()], at, at+1)
	return true, nil
}

func (o *memOutbox) Delivered(_ context.Context, d callback.Delivery) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.settle(d)
}

func (o *memOutbox) Postpone(_ context.Context, d, next callback.Delivery) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	settled, err := o.settle(d)
	if settled {
		o.put(next)
	}
	return settled, err
}

func (o *memOutbox) GiveUp(_ context.Context, d, given callback.Delivery) (settled, kept bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if settled, err = o.settle(d); settled {
		o.failed[d.ID] = given
	}
	return settled, settled, err
}

// store puts a callback into the outbox and announces it unless quiet is set.
func (o *memOutbox) store(d callback.Delivery, quiet bool) {
	o.mu.Lock()
	o.put(d)
	o.mu.Unlock()
	if !quiet {
		o.note(d.Lane(), d.DueAt)
	}
}

// counts returns how many callbacks are pending and how many were given up.
func (o *memOutbox) counts() (pending, failed int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, owed := range o.owed {
		pending += len(owed)
	}
	return pending, len(o.failed)
}

// attempt is one that a memSender has seen.
type attempt struct {
	id      string
	at      time.Duration // since the beginning of the test
	attempt int
}

// memSender is a network. A receiver whose name begins with "down" answers nothing
// until the request has waited for as long as it may, and any other one answers
// after a while.
type memSender struct {
	mu       sync.Mutex
	began    time.Time
	attempts []attempt
	arrived  map[string]int
	// answer, when set, says what becomes of an attempt. took is how long that
	// takes. No lock guards the two: a test sets them while no delivery is in
	// progress, so before it owes a callback or after a synctest.Wait.
	answer func(owed callback.Owed) *callback.Failure
	took   time.Duration
	// busy and most count the deliveries in progress, by destination and in all.
	busy, most map[string]int
}

const requestTimeout = 15 * time.Second

func newMemSender() *memSender {
	return &memSender{began: time.Now(), arrived: map[string]int{}, busy: map[string]int{}, most: map[string]int{}, took: 10 * time.Millisecond}
}

func (s *memSender) Send(ctx context.Context, owed callback.Owed) *callback.Failure {
	destination := callback.Destination(owed.Webhook)
	s.enter(owed, destination)
	defer s.leave(destination)
	took, failure := s.took, (*callback.Failure)(nil)
	if strings.HasPrefix(destination, "down") {
		took, failure = requestTimeout, &callback.Failure{Reason: "no answer in time"}
	} else if s.answer != nil {
		failure = s.answer(owed)
	}
	select {
	case <-time.After(took):
	case <-ctx.Done():
		return &callback.Failure{Reason: "cut short"}
	}
	if failure == nil {
		s.mu.Lock()
		s.arrived[owed.ID]++
		s.mu.Unlock()
	}
	return failure
}

func (s *memSender) enter(owed callback.Owed, destination string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, attempt{owed.ID, time.Since(s.began), owed.Attempts + 1})
	for _, name := range []string{destination, ""} {
		s.busy[name]++
		s.most[name] = max(s.most[name], s.busy[name])
	}
}

func (s *memSender) leave(destination string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy[destination]--
	s.busy[""]--
}

// seen returns the attempts so far, and those of one event when id is not empty.
func (s *memSender) seen(id string) (seen []attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.attempts {
		if id == "" || a.id == id {
			seen = append(seen, a)
		}
	}
	return seen
}

// inProgress returns how many deliveries to a destination are in progress, and the
// most there were. They are those to all destinations for the name "".
func (s *memSender) inProgress(destination string) (now, most int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy[destination], s.most[destination]
}

func (s *memSender) hasArrived(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arrived[id]
}

// fixture is a courier at work, in a bubble with a clock of its own.
type fixture struct {
	t      *testing.T
	outbox *memOutbox
	sender *memSender
	slots  *Slots
	log    *strings.Builder
	stop   context.CancelFunc
	wait   func()
	n      int
}

// startCourier starts a courier, which stops at the end of the test.
func startCourier(t *testing.T, change func(*Options, *fixture)) *fixture {
	t.Helper()
	f := &fixture{t: t, outbox: newMemOutbox(), sender: newMemSender(), slots: NewSlots(), log: &strings.Builder{}}
	opts := Options{Logger: slog.New(slog.NewTextHandler(f.log, nil))}
	if change != nil {
		change(&opts, f)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	f.wait = NewCourier(f.outbox, f.sender, f.slots, opts).Start(ctx)
	t.Cleanup(func() {
		cancel()
		f.wait()
	})
	return f
}

// owe makes the server owe a callback to a receiver, due now.
func (f *fixture) owe(tenant, host string) callback.Delivery {
	return f.oweAt(tenant, host, time.Now())
}

func (f *fixture) oweAt(tenant, host string, at time.Time) callback.Delivery {
	d := f.delivery(tenant, host, at)
	f.outbox.store(d, false)
	return d
}

func (f *fixture) delivery(tenant, host string, at time.Time) callback.Delivery {
	f.n++
	return callback.Delivery{
		ID: fmt.Sprintf("evt-%d", f.n), TenantID: tenant, TaskID: fmt.Sprintf("t-%d", f.n), Command: "send",
		Webhook: "https://user:s3cret@" + host + "/hook?token=s3cret", OccurredAt: at, DueAt: at, RoundStartedAt: at,
	}
}

// pass lets time go by and waits until nothing more happens in it.
func (f *fixture) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (f *fixture) expect(pending, failed int) {
	f.t.Helper()
	if p, g := f.outbox.counts(); p != pending || g != failed {
		f.t.Fatalf("%d callbacks are pending and %d were given up, want %d and %d", p, g, pending, failed)
	}
}

func TestACallbackIsSentAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.pass(time.Second)
		d := f.owe("acme", "receiver")
		synctest.Wait()
		if seen := f.sender.seen(""); len(seen) != 1 || seen[0] != (attempt{d.ID, time.Second, 1}) {
			t.Fatalf("attempts: %+v, want one at once", seen)
		}
		f.expect(1, 0) // nobody has answered yet
		f.pass(f.sender.took)
		f.expect(0, 0)
		f.pass(time.Hour)
		if n := len(f.sender.seen("")); n != 1 || f.log.Len() != 0 {
			t.Fatalf("%d attempts, log %q", n, f.log)
		}
	})
}

// TestAFailedAttemptIsRepeated: the pauses double, up to a limit, and half of each
// is left to chance. Where the operator has limited the attempts, the callback is
// given up after the last one.
func TestAFailedAttemptIsRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, func(opts *Options, _ *fixture) { opts.MaxDelay, opts.Policy.MaxAttempts = 6*time.Second, 5 })
		f.sender.answer = func(callback.Owed) *callback.Failure {
			return &callback.Failure{Reason: "answered 503", Answered: true}
		}
		d := f.owe("acme", "receiver")
		f.pass(time.Minute)
		seen := f.sender.seen(d.ID)
		if len(seen) != 5 {
			t.Fatalf("attempts: %+v, want 5", seen)
		}
		for i, most := range []time.Duration{2, 4, 6, 6} {
			most *= time.Second
			pause := seen[i+1].at - seen[i].at - f.sender.took
			if pause < most/2 || pause > most || seen[i+1].attempt != i+2 {
				t.Errorf("a pause of %s before attempt %d, want %s to %s", pause, seen[i+1].attempt, most/2, most)
			}
		}
		f.expect(0, 1)
		given := f.outbox.failed[d.ID]
		if given.Attempts != 5 || given.LastError != "answered 503" || !given.LastAttemptAt.Equal(f.sender.began.Add(seen[4].at+f.sender.took)) {
			t.Errorf("given up as %+v", given)
		}
		line := f.log.String()
		if !strings.Contains(line, "codeq_callback_given_up") || !strings.Contains(line, d.ID) || !strings.Contains(line, "receiver:443") || !strings.Contains(line, `reason="answered 503"`) {
			t.Errorf("the log says %q", line)
		}
		if strings.Contains(line, "s3cret") || strings.Contains(line, "user") {
			t.Errorf("the log shows the webhook: %q", line)
		}
	})
}

func TestACallbackArrivesAfterFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.answer = func(owed callback.Owed) *callback.Failure {
			if owed.Attempts < 3 {
				return &callback.Failure{Reason: "answered 500", Answered: true}
			}
			return nil
		}
		d := f.owe("acme", "receiver")
		f.pass(time.Minute)
		f.expect(0, 0)
		if n := len(f.sender.seen(d.ID)); n != 4 || f.sender.hasArrived(d.ID) != 1 {
			t.Fatalf("%d attempts, arrived %d times", n, f.sender.hasArrived(d.ID))
		}
	})
}

// TestAReceiverHasADay is the promise of the defaults: a callback is sent until the
// receiver takes it, for 24 hours at most. A receiver that comes back after 23 has
// what it missed within the longest pause. All of that takes some seventy attempts
// and not thousands.
func TestAReceiverHasADay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const day, longestPause = 24 * time.Hour, 30 * time.Minute
		f := startCourier(t, nil)
		f.sender.answer = func(owed callback.Owed) *callback.Failure {
			if strings.Contains(owed.Webhook, "back") && time.Since(f.sender.began) >= day-time.Hour {
				return nil
			}
			return &callback.Failure{Reason: "answered 503", Answered: true}
		}
		late, never := f.owe("acme", "back"), f.owe("acme", "gone")
		f.pass(day - time.Hour)
		f.expect(2, 0)
		f.pass(longestPause + f.sender.took)
		if f.expect(1, 0); f.sender.hasArrived(late.ID) != 1 {
			t.Fatalf("arrived %d times", f.sender.hasArrived(late.ID))
		}
		f.pass(longestPause)
		f.expect(0, 1)
		given := f.outbox.failed[never.ID]
		// All pauses may be as long as they can be, or half of that.
		if given.Attempts < 57 || given.Attempts > 105 {
			t.Errorf("%d attempts in a day", given.Attempts)
		}
		if last := given.LastAttemptAt.Sub(f.sender.began); last < day-longestPause || last > day+f.sender.took {
			t.Errorf("the last attempt was after %s, want it at the end of the day", last)
		}
	})
}

// TestARefusedDestinationIsNotTriedAgain: the outbound policy would refuse it
// again, and that says nothing about the receiver.
func TestARefusedDestinationIsNotTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.answer = func(callback.Owed) *callback.Failure {
			return &callback.Failure{Reason: "destination not allowed", Final: true}
		}
		d := f.owe("acme", "receiver")
		f.pass(time.Hour)
		f.expect(0, 1)
		if n := len(f.sender.seen(d.ID)); n != 1 || f.outbox.failed[d.ID].LastError != "destination not allowed" {
			t.Fatalf("%d attempts, given up as %+v", n, f.outbox.failed[d.ID])
		}
		if at := f.slots.silentAt(d.Lane().Destination); !at.IsZero() {
			t.Fatalf("the receiver is held for silent since %s", at)
		}
	})
}

// TestOnlyTheLeaderDelivers: a follower sends nothing, a new leader finds what the
// one before it owed, and after the end of a leadership no attempt begins.
func TestOnlyTheLeaderDelivers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var d callback.Delivery
		f := startCourier(t, func(_ *Options, f *fixture) {
			f.outbox.epoch = 0
			d = f.delivery("acme", "receiver", time.Now())
			f.outbox.store(d, true)
		})
		f.pass(time.Hour)
		if n := len(f.sender.seen("")); n != 0 {
			t.Fatalf("a follower has made %d attempts", n)
		}
		f.outbox.lead(3)
		f.pass(followerPause + f.sender.took)
		f.expect(0, 0)

		f.outbox.lead(0)
		f.owe("acme", "receiver")
		f.pass(time.Hour)
		if n := len(f.sender.seen("")); n != 1 {
			t.Fatalf("%d attempts, want none after the end of the leadership", n)
		}
	})
}

// TestTheLeadershipEndsBeforeAnAttempt: the callback was read already, and it is
// for the next leader to send it.
func TestTheLeadershipEndsBeforeAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, func(_ *Options, f *fixture) { f.outbox.meanwhile = func() { f.outbox.epoch = 0 } })
		f.owe("acme", "receiver")
		f.pass(time.Minute)
		if f.expect(1, 0); len(f.sender.seen("")) != 0 {
			t.Fatalf("a node that does not lead has made the attempts %+v", f.sender.seen(""))
		}
	})
}

// TestTheLeadershipEndsDuringAnAttempt: what came of it cannot be stored, and the
// next leader sends the same event again. It can be the same node.
func TestTheLeadershipEndsDuringAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.took = 2 * time.Second
		d := f.owe("acme", "receiver")
		f.pass(time.Second)
		f.outbox.lead(0)
		f.pass(sweepEvery / 2)
		if f.expect(1, 0); f.sender.hasArrived(d.ID) != 1 {
			t.Fatalf("arrived %d times", f.sender.hasArrived(d.ID))
		}
		f.outbox.lead(2)
		f.pass(followerPause + f.sender.took)
		f.expect(0, 0)
		if seen := f.sender.seen(d.ID); len(seen) != 2 || seen[1].attempt != 1 {
			t.Fatalf("attempts: %+v, want the first one twice", seen)
		}
	})
}

// TestANewLeadershipDuringAnAttempt: the node leads again before the attempt has
// ended, so nobody sends the event a second time.
func TestANewLeadershipDuringAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.took = 10 * time.Second
		d := f.owe("acme", "receiver")
		f.pass(time.Second)
		f.outbox.lead(2)
		f.outbox.note(callback.Lane{TenantID: "wakes the loop"}, time.Now())
		f.pass(time.Minute)
		if f.expect(0, 0); len(f.sender.seen(d.ID)) != 1 {
			t.Fatalf("attempts: %+v, want one", f.sender.seen(d.ID))
		}
	})
}

// TestTheOutcomeIsNotStored: the receiver has the callback, so the courier waits
// for the store and does not send it again.
func TestTheOutcomeIsNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		d := f.owe("acme", "receiver")
		synctest.Wait()
		f.outbox.breakWith(errors.New("no quorum"))
		f.pass(10 * time.Minute)
		f.expect(1, 0)
		if n := strings.Count(f.log.String(), "codeq_callback_not_settled"); n < 20 || n > 26 {
			t.Errorf("in ten minutes the log tells %d times of it", n)
		}
		f.outbox.breakWith(nil)
		f.pass(maxFailurePause)
		f.expect(0, 0)
		if n := len(f.sender.seen(d.ID)); n != 1 {
			t.Fatalf("%d attempts, want the one that arrived", n)
		}
	})
}

// TestTheStoreFails: the courier leaves it alone for a moment and goes on.
func TestTheStoreFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, func(_ *Options, f *fixture) { f.outbox.broken = errors.New("disk full") })
		f.owe("acme", "receiver")
		f.pass(10*failurePause + failurePause/2)
		f.expect(1, 0)
		if f.outbox.fails > 15 {
			t.Fatalf("%d reads in 10 pauses", f.outbox.fails)
		}
		f.outbox.breakWith(nil)
		f.pass(failurePause)
		f.expect(0, 0)
	})
}

// TestAnUnannouncedCallbackIsFound: a commit whose outcome nobody knew has taken
// effect after all.
func TestAnUnannouncedCallbackIsFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.pass(time.Second)
		f.outbox.store(f.delivery("acme", "receiver", time.Now()), true)
		f.pass(time.Second)
		f.expect(1, 0)
		f.pass(sweepEvery)
		f.expect(0, 0)
	})
}

// TestAReceiverThatIsDownHoldsNobodyUp: it has thousands of callbacks to come, and
// those to others go out at once.
func TestAReceiverThatIsDownHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		for range 5000 {
			f.owe("acme", "down")
		}
		f.pass(time.Minute)
		for i := range 100 {
			f.owe([]string{"acme", "umbrella"}[i%2], "receiver")
		}
		f.pass(20 * f.sender.took)
		if p, _ := f.outbox.counts(); p != 5000 {
			t.Fatalf("%d callbacks are pending, want those of the receiver that is down", p)
		}
		if busy, most := f.sender.inProgress("down:443"); most > firstPerDestination || busy != 1 {
			t.Fatalf("a receiver that is down had %d deliveries and has %d", most, busy)
		}
		if f.outbox.bodies > perTurn {
			t.Fatalf("%d callbacks were read at a time", f.outbox.bodies)
		}
	})
}

// TestInventedReceiversHoldNobodyUp: a tenant names thousands of receivers that do
// not exist. A tenant that names a new one is served all the same, whether the
// node knows the receiver or not.
func TestInventedReceiversHoldNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.owe("umbrella", "receiver")
		f.pass(time.Second)
		for i := range 3000 {
			f.owe("acme", fmt.Sprintf("down-%d", i))
		}
		f.pass(time.Minute)
		if busy, _ := f.sender.inProgress(""); busy != maxSilent {
			t.Fatalf("%d deliveries are in progress, want %d", busy, maxSilent)
		}
		known, unknown := f.owe("umbrella", "receiver"), f.owe("umbrella", "another")
		f.pass(2 * f.sender.took)
		if f.sender.hasArrived(known.ID) != 1 {
			t.Fatal("a receiver that answers has to wait for those that do not")
		}
		f.pass(requestTimeout)
		if f.sender.hasArrived(unknown.ID) != 1 {
			t.Fatal("the callback of another tenant has to wait for all of them")
		}
	})
}

// TestDeliveriesInProgressAreBounded, to one receiver and to all of them.
func TestDeliveriesInProgressAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.took = time.Second
		for i := range 4000 {
			f.owe("acme", fmt.Sprintf("receiver-%d", i%20))
		}
		f.pass(10 * time.Second)
		_, all := f.sender.inProgress("")
		_, one := f.sender.inProgress("receiver-1:443")
		if all != maxInProgress || one > maxPerDestination {
			t.Fatalf("%d deliveries at a time, %d to one receiver", all, one)
		}
		f.pass(time.Minute)
		f.expect(0, 0)

		for range 500 {
			f.owe("acme", "receiver-1")
		}
		f.pass(4 * time.Second)
		if _, one := f.sender.inProgress("receiver-1:443"); one != maxPerDestination {
			t.Fatalf("a receiver that answers gets %d at a time, want %d", one, maxPerDestination)
		}
		f.pass(time.Minute)
		f.expect(0, 0)

		// One that refuses has answered as well.
		f.sender.answer = func(callback.Owed) *callback.Failure {
			return &callback.Failure{Reason: "answered 503", Answered: true}
		}
		for range 500 {
			f.owe("acme", "refuses")
		}
		f.pass(4 * time.Second)
		if _, one := f.sender.inProgress("refuses:443"); one != maxPerDestination {
			t.Fatalf("a receiver that refuses gets %d at a time, want %d", one, maxPerDestination)
		}
	})
}

// TestMoreNewsThanRoom: while the loop waits for the store, it is told of more lanes
// than it has room for. It looks for the others as soon as it can, and not with the
// next sweep. Most of the lanes are empty by then, which spares the test some work.
func TestMoreNewsThanRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.pass(time.Second)
		f.outbox.mu.Lock() // the loop gets through half a round at most
		for i := range 3 * maxLanes {
			d := f.delivery("acme", fmt.Sprintf("receiver-%d", i), time.Now())
			if i%64 == 0 {
				f.outbox.put(d)
			}
			f.outbox.note(d.Lane(), d.DueAt)
		}
		f.outbox.mu.Unlock()
		f.pass(sweepEvery / 2)
		f.expect(0, 0)
	})
}

// TestACallbackThatWaitedTooLong: for two days no node has led. Every callback
// gets an attempt. If the receiver is still there that is all it takes. If it is
// not, the first attempts say so for all the others, which would keep the node
// busy for days otherwise.
func TestACallbackThatWaitedTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		for range 1000 {
			f.oweAt("acme", "receiver", time.Now().Add(-48*time.Hour))
			f.oweAt("acme", "down", time.Now().Add(-48*time.Hour))
		}
		f.pass(time.Minute)
		f.expect(0, 1000)
		if n := len(f.sender.seen("")); n > 1000+2*firstPerDestination {
			t.Fatalf("%d attempts for 1000 callbacks that arrive and 1000 to a receiver that is down", n)
		}
		attempted, spared := 0, 0
		for _, given := range f.outbox.failed {
			switch {
			case given.Attempts == 1 && given.LastError == "no answer in time":
				attempted++
			case given.Attempts == 0 && given.LastError == "the receiver did not answer in time":
				spared++
			default:
				t.Fatalf("given up as %+v", given)
			}
		}
		if attempted == 0 || attempted+spared != 1000 {
			t.Fatalf("%d were tried and %d were not", attempted, spared)
		}
	})
}

// slowLimiter lets one request to a URL through in every pause. For one that says
// "soon" it refuses every other request and names no time.
type slowLimiter struct {
	pause time.Duration
	next  map[string]time.Time
	looks int
}

func (l *slowLimiter) Allow(_ context.Context, scope, subject string, _ ratelimit.Bucket) (ratelimit.Decision, error) {
	if scope != "webhook" {
		return ratelimit.Decision{}, nil
	}
	if strings.Contains(subject, "fails") {
		return ratelimit.Decision{}, errors.New("the limiter is broken")
	}
	if strings.Contains(subject, "soon") {
		l.looks++
		return ratelimit.Decision{Allowed: l.looks%2 == 0}, nil
	}
	now := time.Now()
	if wait := l.next[subject].Sub(now); wait > 0 {
		return ratelimit.Decision{RetryAfter: wait}, nil
	}
	l.next[subject] = now.Add(l.pause)
	return ratelimit.Decision{Allowed: true}, nil
}

// TestTheRateLimitOfWebhooks holds up the receiver that has reached it, costs no
// attempt, and nobody else has to wait.
func TestTheRateLimitOfWebhooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := &slowLimiter{pause: 6 * time.Second, next: map[string]time.Time{}}
		f := startCourier(t, func(opts *Options, _ *fixture) {
			opts.Limiter, opts.Bucket = limiter, ratelimit.Bucket{RequestsPerMinute: 10, BurstSize: 1}
		})
		for range 10 {
			f.owe("acme", "receiver")
			f.owe("acme", "fails")
			f.owe("acme", "soon")
		}
		f.pass(time.Second)
		f.expect(9, 0)
		if limiter.looks != 20 {
			t.Fatalf("the limiter was asked %d times for 10 callbacks that it lets through the second time", limiter.looks)
		}
		other := f.owe("acme", "another")
		f.pass(2 * f.sender.took)
		if f.sender.hasArrived(other.ID) != 1 {
			t.Fatal("another receiver has to wait")
		}
		f.pass(30 * time.Second)
		f.expect(4, 0)
		f.pass(30 * time.Second)
		f.expect(0, 0)
		for _, a := range f.sender.seen("") {
			if a.attempt != 1 {
				t.Fatalf("waiting counts as an attempt: %+v", a)
			}
		}
	})
}

// TestTheServerStops: no attempt begins, those in progress may end, and one that
// takes too long is cut short and stays owed.
func TestTheServerStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startCourier(t, nil)
		f.sender.took = grace / 2 // before a callback is owed: its delivery reads this
		f.owe("acme", "down")
		quick := f.owe("acme", "receiver")
		synctest.Wait()
		f.stop()
		synctest.Wait()
		f.owe("acme", "receiver")
		began := time.Now()
		f.wait()
		if took := time.Since(began); took != grace {
			t.Errorf("the server waited %s, want %s", took, grace)
		}
		if n := len(f.sender.seen("")); n != 2 || f.sender.hasArrived(quick.ID) != 1 {
			t.Errorf("%d attempts, the one in progress arrived %d times", n, f.sender.hasArrived(quick.ID))
		}
		f.expect(2, 0)
		for _, lane := range f.outbox.owed {
			for _, owed := range lane {
				if owed.Attempts != 0 {
					t.Errorf("an attempt that the server cut short counts: %+v", owed.Delivery)
				}
			}
		}
	})
}

// TestAServerThatDoesNotWaitForReceivers: its courier goes on until the server stops,
// and then cuts short what is in progress as soon as nobody wants to wait any more.
func TestAServerThatDoesNotWaitForReceivers(t *testing.T) {
	for name, waits := range map[string]time.Duration{"at once": 0, "after a while": grace / 3} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				until, end := context.WithCancel(context.Background())
				defer end()
				f := startCourier(t, func(o *Options, _ *fixture) { o.WaitUntil = until })
				if waits == 0 {
					end()
				}
				f.owe("acme", "down")
				quick := f.owe("acme", "receiver")
				f.pass(time.Second)
				if f.sender.hasArrived(quick.ID) != 1 {
					t.Error("the courier has stopped before the server did")
				}
				f.stop()
				time.AfterFunc(waits, end)
				began := time.Now()
				f.wait()
				if took := time.Since(began); took != waits {
					t.Errorf("the server waited %s, want %s", took, waits)
				}
				f.expect(1, 0)
			})
		})
	}
}

// TestTheServerStopsWithNews: while the loop is busy the server stops and another
// callback becomes due. The loop learns of both at once, and leaves the callback.
func TestTheServerStopsWithNews(t *testing.T) {
	for range 10 { // if it could go by either of them, it would be left to chance
		synctest.Test(t, func(t *testing.T) {
			f := startCourier(t, func(_ *Options, f *fixture) {
				late := f.delivery("acme", "another", time.Now())
				f.outbox.meanwhile = func() {
					f.stop()
					f.outbox.put(late)
					f.outbox.note(late.Lane(), late.DueAt)
				}
			})
			d := f.owe("acme", "receiver")
			f.pass(time.Minute)
			if seen := f.sender.seen(""); len(seen) != 1 || seen[0].id != d.ID {
				t.Fatalf("attempts: %+v, want only the one that began before", seen)
			}
		})
	}
}

// TestCouriersShareTheirSlots: what one of them gives back another one takes.
func TestCouriersShareTheirSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := NewSlots()
		share := func(_ *Options, f *fixture) { f.slots = slots }
		first, second := startCourier(t, share), startCourier(t, share)
		first.sender.took, second.sender.took = time.Second, time.Second
		for i := range 2000 {
			first.owe("acme", fmt.Sprintf("receiver-%d", i%40))
			second.owe("acme", fmt.Sprintf("receiver-%d", i%40))
		}
		for range 60 {
			one, _ := first.sender.inProgress("")
			other, _ := second.sender.inProgress("")
			if one+other > maxInProgress {
				t.Fatalf("%d and %d deliveries are in progress", one, other)
			}
			first.pass(time.Second)
		}
		first.expect(0, 0)
		second.expect(0, 0)
	})
}
