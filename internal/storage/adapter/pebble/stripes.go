package pebble

import (
	"hash/maphash"
	"slices"
	"sync"
)

// stripeCount is how many locks one set of stripes has. Two names on one stripe
// wait for each other for no reason, until a commit is done. One fsync, or one round
// of Raft, is for all the commits that wait for it, so with few locks few of them
// share it: with 32 of them, 256 producers got a fifth of what they get without a key.
// With 1<<16, two batches of 64 tasks have a stripe in common one time in sixteen,
// and at 8 bytes each they take 512 KiB.
const stripeCount = 1 << 16

// stripeSeed is another one in every process, so nobody can choose names that share
// a stripe.
var stripeSeed = maphash.MakeSeed()

// stripes are locks that names share by their hash. A store has one set for its
// tasks (lockTask) and one for the keys of its creates (lockKey).
type stripes struct {
	mu [stripeCount]sync.Mutex
	// onWait, when set, runs before a caller waits for a stripe. In the set of the
	// tasks it also runs before one waits for the in-flight mark of a task, for the
	// delayed-move flag of a queue or for an index entry that another commit
	// removes. Tests use it to order two changes; production leaves it nil.
	onWait func()
}

func (s *stripes) noteWait() {
	if s.onWait != nil {
		s.onWait()
	}
}

func (*stripes) of(name string) int {
	return int(maphash.String(stripeSeed, name) % stripeCount)
}

func (s *stripes) lock(stripe int) {
	if s.mu[stripe].TryLock() {
		return
	}
	s.noteWait()
	s.mu[stripe].Lock()
}

// lockAll takes the stripes of several names, always in the same order, so two
// callers with names in common never wait for each other.
func (s *stripes) lockAll(names []string) heldStripes {
	held := make([]int, len(names))
	for i, name := range names {
		held[i] = s.of(name)
	}
	slices.Sort(held)
	held = slices.Compact(held)
	for _, stripe := range held {
		s.lock(stripe)
	}
	return heldStripes{stripes: s, held: held}
}

// heldStripes are the stripes of several names.
type heldStripes struct {
	stripes *stripes
	held    []int
}

// Unlock gives all of them back.
func (h heldStripes) Unlock() {
	for _, stripe := range h.held {
		h.stripes.mu[stripe].Unlock()
	}
}

// freeStripes are stripes that somebody took one by one and without waiting. So
// they can be taken in any order, and while holding a lock that the holder of a
// stripe may wait for. The one goroutine that takes them gives them back.
type freeStripes struct {
	stripes *stripes
	held    map[int]struct{}
}

// take reports whether the stripe of name is in hand. It is not when somebody else
// has it.
func (f *freeStripes) take(name string) bool {
	stripe := f.stripes.of(name)
	if _, held := f.held[stripe]; held {
		return true
	}
	if !f.stripes.mu[stripe].TryLock() {
		return false
	}
	if f.held == nil {
		f.held = map[int]struct{}{}
	}
	f.held[stripe] = struct{}{}
	return true
}

// Unlock gives all of them back.
func (f *freeStripes) Unlock() {
	for stripe := range f.held {
		f.stripes.mu[stripe].Unlock()
	}
	clear(f.held)
}
