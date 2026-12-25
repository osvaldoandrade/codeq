package repository

import "context"

// ClaimWaiter lets a claim that found nothing sleep until one of its queues
// has activity, which is anything that may let a claim succeed: a task became
// ready, a delayed task is due, the leader of the store changed. It replaces
// polling.
//
// The order of use matters:
//
//	waiter := repo.ClaimWaiter(commands, tenantID)
//	defer waiter.Close()
//	for {
//		// claim; return if it took a task or failed
//		if !waiter.Wait(ctx) {
//			return // ctx ended
//		}
//	}
//
// The waiter exists before the claim looks at the queues, so a task that
// arrives between the attempt and the wait is not missed: Wait then returns at
// once. One goroutine uses a waiter.
type ClaimWaiter interface {
	// Wait blocks until another claim attempt may succeed and reports true.
	// It also returns true after a few seconds without activity, so that a
	// missed signal delays a claim and never strands it. It reports false
	// when ctx ends first.
	//
	// Calling Wait says that the attempt before it took nothing.
	Wait(ctx context.Context) bool
	// Close ends the wait. If this claim was woken for a queue and did not
	// get to it (it took a task of another queue, failed, or its caller went
	// away), the next claim is woken instead. Call it once.
	Close()
}
