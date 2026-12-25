package chaos

// checkLeases is I2: the server accepts a result only from the worker that
// holds the lease. Redelivery after a lease expired or was given back is
// allowed (delivery is at least once), so every rule below fires only when a
// lease certainly still stood.
func (c *checker) checkLeases() {
	for _, id := range sortedKeys(c.deliveries) {
		c.checkOneFinisher(id)
		c.checkExclusiveDelivery(id)
		c.checkHolderOnly(id)
	}
}

// checkOneFinisher forbids two deliveries of one task from both having a
// result acknowledged when the first still held its lease as the second was
// claimed. If that lease had expired or been given back, the second delivery
// is the redelivery at-least-once permits, and a late result of the first
// that slips in next to it is tolerated.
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
