// Package crew has the goroutines that work on the messages of a gRPC stream.
//
// A goroutine for each message would leave the number of them to the client. It
// would also start with a small stack every time, and copy it again and again on
// the way down into the storage. A crew is bounded, and its goroutines take one
// message after another with the stack that they have.
package crew

import "sync"

// PerStream is how many messages of one stream the server works on at a time. The
// Readys of a worker stream do not count: they wait for tasks, and have a limit of
// their own (limits.Limits.MaxReadyPerStream).
const PerStream = 1024

// Crew is the goroutines for the messages of one stream. Whoever reads the stream
// calls Do, for one message after another, and nobody does once Wait is called.
type Crew struct {
	limit int // on size. 0 is none

	mu    sync.Mutex
	freed *sync.Cond // a goroutine has become idle
	size  int
	// idle has the inbox of each goroutine without work. The last one to become
	// idle is the first to get work again. So the others stay idle when the client
	// needs fewer of them, and the garbage collector takes their stacks back.
	idle []chan func()
}

// New returns a crew of up to limit goroutines, or of any number when limit is 0.
func New(limit int) *Crew {
	c := &Crew{limit: limit}
	c.freed = sync.NewCond(&c.mu)
	return c
}

// Do has a goroutine of the crew run work. It waits for one while all of them are
// busy, so that the stream is not read any further and the client has to wait too.
func (c *Crew) Do(work func()) {
	c.mu.Lock()
	for len(c.idle) == 0 && c.size == c.limit && c.limit > 0 {
		c.freed.Wait()
	}
	last := len(c.idle) - 1
	if last < 0 {
		c.size++
		c.mu.Unlock()
		go c.serve(work)
		return
	}
	inbox := c.idle[last]
	c.idle = c.idle[:last]
	c.mu.Unlock()
	inbox <- work
}

// Wait returns when all the work is done, and ends the goroutines.
func (c *Crew) Wait() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.idle) < c.size {
		c.freed.Wait()
	}
	for _, inbox := range c.idle {
		close(inbox)
	}
	c.idle, c.size = nil, 0
}

// serve runs work and what comes after it, until the inbox is closed.
func (c *Crew) serve(work func()) {
	inbox := make(chan func(), 1)
	for work != nil {
		work()
		c.mu.Lock()
		c.idle = append(c.idle, inbox)
		c.mu.Unlock()
		c.freed.Signal()
		work = <-inbox
	}
}
