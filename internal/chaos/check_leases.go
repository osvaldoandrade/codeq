package chaos

import "github.com/osvaldoandrade/codeq/pkg/domain"

// checkLeases is I2: the server accepts a result only from the worker that
// holds the lease. Redelivery after a lease expired or was given back is
// allowed (delivery is at least once), so every rule below fires only when a
// lease certainly still stood.
func (c *checker) checkLeases() {
	for _, id := range sortedKeys(c.deliveries) {
		c.checkOneFinisher(id)
		c.checkExclusiveDelivery(id)
		c.checkHolderOnly(id)
		c.checkHolderHeard(id)
	}
}

// checkOneFinisher forbids two deliveries of one task from both having a
// result acknowledged when the first still held its lease as the second was
// claimed. Two acknowledged results are wrong in any case (I1, finished-twice);
// here the second worker should not have had the task at all.
func (c *checker) checkOneFinisher(id string) {
	claims := c.deliveries[id]
	for i, first := range claims {
		if !c.finished(first) {
			continue
		}
		for _, second := range claims[i+1:] {
			if c.finished(second) && c.heldThrough(first, second.Start, second.End) {
				c.fail(i2, "two-deliveries-finished", id, "results of deliveries %s and %s were both acknowledged, and %s still held its lease when %s was claimed",
					first.Delivery, second.Delivery, first.Delivery, second.Delivery)
				return
			}
		}
	}
}

// finished reports whether a result of the delivery was acknowledged.
func (c *checker) finished(claim *Op) bool {
	for _, op := range c.followups[claim.Delivery] {
		if op.Kind == KindResult && op.Outcome == Ack {
			return true
		}
	}
	return false
}

// checkExclusiveDelivery forbids a second claim from returning a task while
// an earlier delivery certainly still holds its lease.
func (c *checker) checkExclusiveDelivery(id string) {
	claims := c.deliveries[id]
	for i, first := range claims {
		for _, second := range claims[i+1:] {
			if second.Delivery == first.Delivery {
				c.fail(i2, "one-claim-delivered-twice", id, "%s got delivery %s at %s and again at %s", first.Worker, first.Delivery, stamp(first.End), stamp(second.End))
				return
			}
			if c.heldThrough(first, second.Start, second.End) {
				c.fail(i2, "delivered-under-valid-lease", id, "delivery %s (%s, %ds lease from %s) still held it when delivery %s claimed it at %s",
					first.Delivery, first.Worker, first.LeaseSeconds, stamp(first.Start), second.Delivery, stamp(second.End))
				return
			}
		}
	}
}

// checkHolderOnly forbids the server from acknowledging a result, nack or
// abandon of a delivery while a later delivery to another worker certainly
// holds the lease.
func (c *checker) checkHolderOnly(id string) {
	claims := c.deliveries[id]
	for i, stale := range claims {
		for _, holder := range claims[i+1:] {
			if holder.Worker == stale.Worker || holder.Start.Before(stale.End) {
				continue
			}
			if op := c.acceptedWhileHeld(stale, holder); op != nil {
				c.fail(i2, "accepted-from-non-holder", id, "the %s of delivery %s (%s) was acknowledged at %s while delivery %s (%s) held the lease",
					op.Kind, stale.Delivery, stale.Worker, stamp(op.End), holder.Delivery, holder.Worker)
				return
			}
		}
	}
}

// checkHolderHeard forbids the server to tell the worker that certainly holds the lease
// that it does not: the worker would drop work that it has done, and the task would
// wait for the end of the lease to be done once more. That nobody has asked to cancel a
// task (cancel_not_requested) says nothing about the lease.
func (c *checker) checkHolderHeard(id string) {
	for _, claim := range c.deliveries[id] {
		for _, op := range c.followups[claim.Delivery] {
			if op.Outcome == Rejected && aboutTheTask[op.Error] && op.Error != domain.ErrCancelNotRequested.Code && c.heldThrough(claim, op.Start, op.End) {
				c.fail(i2, "refused-from-holder", id, "the %s of delivery %s (%s, %ds lease from %s) was refused at %s with %s, and it still held the lease",
					op.Kind, claim.Delivery, claim.Worker, claim.LeaseSeconds, stamp(claim.Start), stamp(op.End), op.Error)
				return
			}
		}
	}
}

// acceptedWhileHeld returns an acknowledged operation of the stale delivery
// that ran entirely while holder certainly held the lease, or nil.
func (c *checker) acceptedWhileHeld(stale, holder *Op) *Op {
	for _, op := range c.followups[stale.Delivery] {
		if op.Outcome == Ack && c.heldThrough(holder, op.Start, op.End) {
			return op
		}
	}
	return nil
}
