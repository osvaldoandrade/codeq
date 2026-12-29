package pebble

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

var errBrokenWrite = errors.New("the write broke off")

// breakOff lets one deed happen whose first write panics, before the store has it or
// after that. It reports whether the deed came to a write.
func (w *waitingWorld) breakOff(d deed, r *rand.Rand) (broke bool) {
	for _, shard := range w.shards {
		if r.IntN(2) == 0 {
			shard.leader.before = func() error { panic(errBrokenWrite) }
		} else {
			shard.leader.after = func() { panic(errBrokenWrite) }
		}
	}
	defer func() {
		for _, shard := range w.shards {
			shard.leader.before, shard.leader.after = nil, nil
		}
		if p := recover(); p != nil {
			if p != any(errBrokenWrite) {
				panic(p)
			}
			broke = true
		}
	}()
	_ = d.do(w, r)
	return false
}

// held names what is taken in a shard that nobody uses.
func (s *worldShard) held() []string {
	var held []string
	free := func(name string, lock *sync.Mutex) {
		if !lock.TryLock() {
			held = append(held, name)
			return
		}
		lock.Unlock()
	}
	if s.db.waiting.commits.TryLock() {
		s.db.waiting.commits.Unlock()
	} else {
		held = append(held, "the lock of the count")
	}
	free("the lock of the absolute deadlines", &s.db.absoluteMu)
	free("the lock of the dispatch index", &s.repo.dispatchMu)
	for i := range stripeCount {
		free("the stripe of a task", &s.db.stripes.mu[i])
		free("the stripe of a create key", &s.db.keyStripes.mu[i])
	}
	for key := range s.db.waiting.held {
		held = append(held, "the entry "+key)
	}
	for id := range s.repo.inflight {
		held = append(held, "the task "+id)
	}
	s.repo.delayedMoves.Range(func(queue, _ any) bool {
		held = append(held, fmt.Sprintf("the delayed tasks of %q", queue))
		return true
	})
	return held
}

// TestAWriteThatPanicsHoldsUpNobody: the HTTP server survives a handler that panics, so
// what the handler has taken for a write has to be free again. Nobody knows whether the
// write was made. The next leadership counts what is there.
func TestAWriteThatPanicsHoldsUpNobody(t *testing.T) {
	w := newWaitingWorld(t, 1, true, quotaStepByStep)
	shard := &w.shards[0]
	r := rand.New(rand.NewPCG(960, 1))
	broke := map[string]int{"time": 1, "new leadership": 1} // these two write nothing
	missing := w.deeds()                                    // that have not worked and broken off yet
	for step := 0; step < 1000 || len(missing) > 0; step++ {
		if step == 20_000 {
			t.Fatalf("the run is not worth much: these never worked or never broke off: %+v", missing)
		}
		deeds := w.deeds()
		if len(missing) > 0 && r.IntN(2) == 0 {
			deeds = missing
		}
		d := deeds[r.IntN(len(deeds))]
		if r.IntN(3) > 0 {
			w.do(t, d, r)
		} else if w.breakOff(d, r) {
			broke[d.name]++
			if held := shard.held(); len(held) > 0 {
				t.Fatalf("step %d: a write of %q panicked, and these are still taken: %q", step, d.name, held)
			}
			shard.leader.epoch.Add(1)
			w.settle(t)
			requireCounted(t, fmt.Sprintf("step %d, a write of %q panicked", step, d.name), w.waiting, shard.db)
		}
		missing = slices.DeleteFunc(missing, func(d deed) bool { return w.worked[d.name] > 0 && broke[d.name] > 0 })
	}
	t.Logf("what worked: %v; what broke off: %v", w.worked, broke)
}
