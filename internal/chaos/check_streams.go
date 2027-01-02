package chaos

import "time"

// notBackSince returns the clients, of those given, that have done nothing yet that
// they began after a moment and that the server acknowledged. A client that has lost
// its node is back when something that it began since then got through: an answer to
// what it had sent before says only that the old connection still had one.
func notBackSince(ops []Op, clients []string, since time.Time) []string {
	back := map[string]bool{}
	for i := range ops {
		if op := &ops[i]; op.Outcome == Ack && op.Start.After(since) && endsSomething(op.Kind) {
			back[op.Client] = true
		}
	}
	var missing []string
	for _, client := range clients {
		if !back[client] {
			missing = append(missing, client)
		}
	}
	return missing
}

// endsSomething reports whether an operation has changed a task for good. That a
// worker gets a task is not enough: it has to get rid of it as well.
func endsSomething(kind Kind) bool {
	return kind == KindCreate || kind == KindResult || kind == KindNack || kind == KindAbandon
}

// renewedUntil returns the earliest moment the lease of a delivery can end after the
// heartbeats that the server had acknowledged by then, and zero when it has not said of
// any how long the lease lasts.
func (c *checker) renewedUntil(delivery string, by time.Time) time.Time {
	var until time.Time
	for _, op := range c.followups[delivery] {
		if op.Kind == KindHeartbeat && op.Outcome == Ack && !op.LeaseUntil.IsZero() && !op.End.After(by) {
			until = later(until, op.LeaseUntil.Add(-c.opt.LeaseSlack))
		}
	}
	return until
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
