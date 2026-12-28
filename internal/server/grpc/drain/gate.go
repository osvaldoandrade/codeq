package drain

import "sync/atomic"

// Gate counts what a stream works on, and can be closed: then nothing more comes in, and
// whoever has closed it learns when the last one has left. NewGate makes one.
type Gate struct {
	// inside is how many are in the gate, and closed less than that when it is closed.
	inside  atomic.Int64
	entered atomic.Int64
	empty   chan struct{}
}

// closed is more than a gate ever holds.
const closed = 1 << 40

// NewGate returns an open gate with nothing in it.
func NewGate() *Gate { return &Gate{empty: make(chan struct{})} }

// Enter returns false when the gate is closed. Otherwise the caller calls Leave.
func (g *Gate) Enter() bool {
	for {
		inside := g.inside.Load()
		if inside < 0 {
			return false
		}
		if g.inside.CompareAndSwap(inside, inside+1) {
			g.entered.Add(1)
			return true
		}
	}
}

// Leave ends what Enter began.
func (g *Gate) Leave() {
	if g.inside.Add(-1) == -closed {
		close(g.empty)
	}
}

// Close lets nothing more in. The channel is closed when all have left. Close is called
// once.
func (g *Gate) Close() <-chan struct{} {
	if g.inside.Add(-closed) == -closed {
		close(g.empty)
	}
	return g.empty
}

// closeEmpty closes the gate if nothing is in it, and reports whether it did.
func (g *Gate) closeEmpty() bool { return g.inside.CompareAndSwap(0, -closed) }

// Empty reports whether nothing is in the gate.
func (g *Gate) Empty() bool { return g.inside.Load()%closed == 0 }

// Entered returns how many have ever come in.
func (g *Gate) Entered() int64 { return g.entered.Load() }
