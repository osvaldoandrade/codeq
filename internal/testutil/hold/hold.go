// Package hold stops goroutines at a point a test chooses, so a test can
// build a state that otherwise lasts an instant: a voter that leads but has
// not applied its log, a proposal that waits behind another one.
package hold

import "sync"

// Gate lets goroutines through until Close, and holds them from then until
// Open. The zero value is open.
type Gate struct {
	mu      sync.Mutex
	closed  chan struct{} // nil while the gate is open
	waiting int
}

// Close makes later Wait calls block. Closing a closed gate changes nothing.
func (g *Gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed == nil {
		g.closed = make(chan struct{})
	}
}

// Open lets every held goroutine continue. Opening an open gate changes
// nothing.
func (g *Gate) Open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed != nil {
		close(g.closed)
		g.closed = nil
	}
}

// Wait returns at once while the gate is open and blocks while it is closed.
func (g *Gate) Wait() {
	g.mu.Lock()
	closed := g.closed
	if closed == nil {
		g.mu.Unlock()
		return
	}
	g.waiting++
	g.mu.Unlock()
	<-closed
	g.mu.Lock()
	g.waiting--
	g.mu.Unlock()
}

// Waiting reports how many goroutines the gate holds.
func (g *Gate) Waiting() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiting
}
