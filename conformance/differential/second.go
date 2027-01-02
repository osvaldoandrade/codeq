package differential

import "time"

// A step is compared down to the second, so it has to happen within one.

// guard is how long before the end of a second no step starts any more. Most steps take
// less than a millisecond.
const guard = 25 * time.Millisecond

// settle waits for the next second if this one is nearly over, and returns the time.
func settle() time.Time {
	now := time.Now()
	if left := now.Truncate(time.Second).Add(time.Second).Sub(now); left < guard {
		time.Sleep(left + time.Millisecond)
		now = time.Now()
	}
	return now
}

// clockWasSet reports whether somebody has set the clock of this machine since the last call,
// as the daemon does that keeps the time. A time of a server can lie outside of the step that
// it is from then. A clock that is only made slower or faster moves by less than that.
func (r *run) clockWasSet() bool {
	const most = 2 * time.Millisecond
	now := time.Now()
	wall, steady := now.Round(0).Sub(r.seen.Round(0)), now.Sub(r.seen)
	r.seen = now
	return (wall - steady).Abs() > most
}

// withinOneSecond reports whether both servers had the same second on their clocks all the
// time.
func withinOneSecond(answers [2]*answer) bool {
	a, b := answers[judge], answers[candidate]
	return min(a.begin.Unix(), b.begin.Unix()) == max(a.end.Unix(), b.end.Unix())
}
