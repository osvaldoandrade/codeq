package pebble

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
)

// throttle spaces out the deliveries of one queue (ADR 0021). A claim takes a
// token for the task it goes for, together with its place, and tokens come at
// the rate the policy of the queue sets. A claim that finds none is turned away
// like one that a cap stops: it treats the queue as empty and sleeps.
//
// No lease has to end for the next token, so an alarm wakes a claim when it is
// there. It is set when a claim is turned away and rings once. A queue has one at
// most, however many claims wait, and none while nobody asks: the claim that
// the alarm wakes takes the token, looks whether more tasks are left
// (TaskRepository.passOn), and is turned away for them on behalf of the next.
//
// The bucket lives in the memory of the server that leads the queue. A server
// that starts, or that becomes the leader, begins with a full burst.
//
// Guarded by InFlight.mu.
type throttle struct {
	bucket *ratelimit.TokenBucket
	alarm  *time.Timer // nil when nobody was turned away since it last rang
	rings  time.Time
}

// throttleLocked returns the throttle that lim asks for, or nil when it asks for
// none. A policy that changed applies from here on.
func (f *InFlight) throttleLocked(q *queueLoad, lim dispatchLimits) *throttle {
	switch {
	case lim.rate == 0:
		q.throttle = nil // an alarm that is set still rings, for nothing
	case q.throttle == nil:
		q.throttle = &throttle{bucket: ratelimit.NewTokenBucket(lim.rate, lim.burst, f.now())}
	default:
		q.throttle.bucket.Configure(lim.rate, lim.burst, f.now())
	}
	return q.throttle
}

// hasTokenLocked reports whether the rate of the queue allows a task now. When
// it does not, a claim is woken as soon as it does.
func (f *InFlight) hasTokenLocked(q *queueLoad, lim dispatchLimits) bool {
	t := f.throttleLocked(q, lim)
	if t == nil {
		return true
	}
	now := f.now()
	wait := t.bucket.Wait(now)
	if wait == 0 {
		return true
	}
	if at := now.Add(wait); t.alarm == nil || at.Before(t.rings) {
		// An earlier token than the one the alarm is set for comes when the
		// policy was changed to a higher rate.
		f.setTokenAlarmLocked(q, t, at, wait)
	}
	return false
}

func (f *InFlight) setTokenAlarmLocked(q *queueLoad, t *throttle, at time.Time, wait time.Duration) {
	if t.alarm != nil {
		t.alarm.Stop()
	}
	var alarm *time.Timer
	alarm = time.AfterFunc(wait, func() {
		f.mu.Lock()
		if t.alarm == alarm {
			t.alarm = nil
		}
		f.mu.Unlock()
		f.wake(q.queue)
	})
	t.alarm, t.rings = alarm, at
}

// returnTokenLocked puts back the token of a claim that found no task. It
// reports whether somebody was turned away for want of it.
func (f *InFlight) returnTokenLocked(q *queueLoad) bool {
	if q.throttle == nil {
		return false
	}
	q.throttle.bucket.Return(f.now())
	return q.throttle.alarm != nil
}
