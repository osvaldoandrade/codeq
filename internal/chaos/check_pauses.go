package chaos

import (
	"slices"
	"time"
)

// heldPause is a time during which a queue certainly was paused: from the end
// of the first request that was answered with the pause to the start of the
// last one.
type heldPause struct {
	command  string
	pausedAt time.Time
	from, to time.Time
}

// contains reports whether the operation was sent and answered in the pause.
func (h heldPause) contains(op *Op) bool {
	return !op.Start.Before(h.from) && !op.End.After(h.to)
}

// heldPauses returns the pauses of a run that were confirmed. To pause a paused
// queue answers with the instant its pause began, and no two pauses share one.
// So two answers with the same instant say that the queue was paused all the
// time between them, whatever became of the requests nobody knows the outcome
// of.
func heldPauses(ops []Op) []heldPause {
	type name struct {
		command string
		began   int64
	}
	seen := map[name]int{}
	var held []heldPause
	for i := range ops {
		op := &ops[i]
		if !answeredWithPause(op) {
			continue
		}
		which := name{op.Command, op.PausedAt.UnixNano()}
		at, known := seen[which]
		if !known {
			at = len(held)
			seen[which] = at
			held = append(held, heldPause{command: op.Command, pausedAt: *op.PausedAt, from: op.End, to: op.Start})
		}
		if op.End.Before(held[at].from) {
			held[at].from = op.End
		}
		if op.Start.After(held[at].to) {
			held[at].to = op.Start
		}
	}
	return slices.DeleteFunc(held, func(h heldPause) bool { return !h.from.Before(h.to) })
}

func answeredWithPause(op *Op) bool {
	return op.Kind == KindPauseQueue && op.Outcome == Ack && op.PausedAt != nil
}

// pausesDuring returns the parts of the pauses that lie between two instants.
func pausesDuring(held []heldPause, from, to time.Time) []heldPause {
	var parts []heldPause
	for _, h := range held {
		if h.from.Before(from) {
			h.from = from
		}
		if h.to.After(to) {
			h.to = to
		}
		if h.from.Before(h.to) {
			parts = append(parts, h)
		}
	}
	return parts
}

// pauses returns the times in which a queue has to hand out nothing.
//
// The record of a pause is in the first shard. The node that leads this shard
// answers the request once the pause is in force there. A node that leads another
// shard hears of it a moment later and may hand out tasks until then. So with
// several shards only the time counts in which one node led them all.
func (c *checker) pauses() []heldPause {
	held := heldPauses(c.ops)
	if c.opt.Shards <= 1 {
		return held
	}
	var parts []heldPause
	for i := range c.ops {
		if op := &c.ops[i]; op.Kind == KindOneLeader {
			parts = append(parts, pausesDuring(held, op.Start, op.End)...)
		}
	}
	return parts
}

// checkPauses is I10: no task of a queue is delivered while the queue is
// paused, and an acknowledged pause lasts until the queue is resumed.
func (c *checker) checkPauses() {
	for _, held := range c.pauses() {
		c.checkNothingDelivered(held)
	}
	c.checkPausesLast()
}

func (c *checker) checkNothingDelivered(held heldPause) {
	for _, id := range sortedKeys(c.deliveries) {
		for _, claim := range c.deliveries[id] {
			if claim.Task.Command == held.command && c.deliveredIn(claim, held) {
				c.fail(i10, "paused-queue-delivered", id, "delivery %s, sent at %s, stamped at %s and answered at %s, comes from %s, which was paused from %s to %s",
					claim.Delivery, stamp(claim.Start), stamp(claim.Task.UpdatedAt), stamp(claim.End), held.command, stamp(held.from), stamp(held.to))
			}
		}
	}
}

// deliveredIn reports whether the server certainly handed the task out during
// the pause: the claim was sent and answered in it, or the server stamped the
// lease in it. The answer alone says nothing about a claim that was sent
// before, because the claim may have had the task when the pause began.
func (c *checker) deliveredIn(claim *Op, held heldPause) bool {
	leased := claim.Task.UpdatedAt
	return held.contains(claim) ||
		(leased.After(held.from.Add(c.opt.ClockSlack)) && leased.Before(held.to.Add(-c.opt.ClockSlack)))
}

// checkPausesLast finds a pause that ended although nobody resumed the queue:
// the server answered with one pause, and later with another one.
func (c *checker) checkPausesLast() {
	latest := map[string]*Op{}
	for i := range c.ops {
		op := &c.ops[i]
		if !answeredWithPause(op) {
			continue
		}
		before := latest[op.Command]
		latest[op.Command] = op
		if before == nil || before.PausedAt.Equal(*op.PausedAt) || c.mayHaveResumed(before, op) {
			continue
		}
		c.fail(i10, "acknowledged-pause-lost", "", "%s was paused since %s, as %s answered at %s; at %s %s answered with a pause since %s, and nobody had resumed the queue",
			op.Command, stamp(*before.PausedAt), before.Node, stamp(before.End), stamp(op.End), op.Node, stamp(*op.PausedAt))
	}
}

// mayHaveResumed reports whether a resume can have ended the pause that one
// request was answered with before the pause that a later one was answered with
// began. A resume with an unknown outcome can arrive any time after it was sent.
func (c *checker) mayHaveResumed(one, later *Op) bool {
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindResumeQueue || op.Command != one.Command || op.Outcome.refused() || !op.Start.Before(later.End) {
			continue
		}
		if op.Outcome == Unknown || op.End.After(one.Start) {
			return true
		}
	}
	return false
}
