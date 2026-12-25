package callbacks

import (
	"sync"
	"time"
)

// A delivery in progress holds its event in memory, and a connection. These
// limits bound what a node has in progress, however much its shards owe.
const (
	maxInProgress = 256
	// maxPerDestination is how many deliveries one host and port gets at a time,
	// and firstPerDestination how many while nobody knows whether it answers.
	maxPerDestination   = 64
	firstPerDestination = 8
	// maxSilent bounds the deliveries to all the destinations that did not
	// answer the last time, or were never asked. However many there are, the
	// rest is for those that answer.
	maxSilent = maxInProgress / 2
	// maxRemembered is how many destinations a node remembers.
	maxRemembered = 10_000
)

// Slots are the deliveries that a node may have in progress, over all its shards.
//
// A destination may have twice as many with every answer, whatever that says, and
// half as many after every attempt without one. So a receiver that is down holds
// one slot for as long as a request waits, and one that comes back has all of its
// own after a few answers.
type Slots struct {
	mu    sync.Mutex
	taken int
	// silent is how many of those taken are for destinations that do not answer.
	silent       int
	destinations map[string]*destination
	// refused is set while somebody has asked for a slot in vain.
	refused bool
	freed   []func()
}

type destination struct {
	taken, limit int
	answers      bool
	// silentAt is when the last attempt began that got no answer, or the zero
	// time when there was one since.
	silentAt time.Time
}

// NewSlots returns the slots of a node.
func NewSlots() *Slots { return &Slots{destinations: map[string]*destination{}} }

// onFreed has wake called when there may be a slot for somebody who got none. It
// is for the time before the first slot is taken.
func (s *Slots) onFreed(wake func()) { s.freed = append(s.freed, wake) }

// take takes up to want slots for deliveries to a destination, and returns how
// many it got.
func (s *Slots) take(name string, want int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, known := s.destinations[name]
	free := firstPerDestination
	if known {
		free = d.limit - d.taken
	}
	if !known || !d.answers {
		free = min(free, maxSilent-s.silent)
	}
	got := min(want, free, maxInProgress-s.taken)
	if got <= 0 {
		s.refused = true
		return 0
	}
	if !known {
		d = &destination{limit: firstPerDestination}
		s.destinations[name] = d
	}
	s.hold(d, got)
	return got
}

// hold changes how many slots d has. The caller holds the lock.
func (s *Slots) hold(d *destination, n int) {
	d.taken += n
	s.taken += n
	if !d.answers {
		s.silent += n
	}
}

// giveBack returns slots of a destination.
func (s *Slots) giveBack(name string, n int) {
	if n == 0 {
		return
	}
	s.mu.Lock()
	d := s.destinations[name]
	s.hold(d, -n)
	if d.taken == 0 && len(s.destinations) > maxRemembered {
		delete(s.destinations, name)
	}
	refused := s.refused
	s.refused = false
	s.mu.Unlock()
	if refused {
		for _, wake := range s.freed {
			wake()
		}
	}
}

// full reports whether no destination gets a slot, and has whoever asks woken
// when that changes.
func (s *Slots) full() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken < maxInProgress {
		return false
	}
	s.refused = true
	return true
}

// learn records whether a destination answered an attempt that began at the given
// time. The caller still has the slot of the attempt.
func (s *Slots) learn(name string, answered bool, began time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.destinations[name]
	taken := d.taken
	s.hold(d, -taken)
	d.answers = answered
	s.hold(d, taken)
	if answered {
		d.limit, d.silentAt = min(2*d.limit, maxPerDestination), time.Time{}
		return
	}
	d.limit, d.silentAt = max(d.limit/2, 1), began
}

// silentAt returns when the last attempt to reach a destination began, if that
// did not answer, and otherwise the zero time.
func (s *Slots) silentAt(name string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, known := s.destinations[name]; known {
		return d.silentAt
	}
	return time.Time{}
}
