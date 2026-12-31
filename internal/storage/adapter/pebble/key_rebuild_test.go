package pebble

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A node that leads again reads its store while calls of its earlier leadership
// are still on their way. The tests of this file stop such a call right before it
// writes, and let it go at a chosen moment of the rebuild.

// calmWorld is a keyWorld in which nothing happens by chance. Its clock stands
// still: a task that waits for a second is due when the next one begins, and with
// a clock that runs that can be between the look at the store and the claim that
// is held to it.
func calmWorld(t *testing.T, policy queuetopic.Policy) *keyWorld {
	t.Helper()
	f := newChangeFixture(t)
	f.stopTime()
	withPolicy(string(worldCmd), policy, f.db)
	return &keyWorld{
		changeFixture: f, t: t, hintCap: f.repo.hintCap, policy: policy, created: 10,
		inHand: map[string]bool{}, late: map[string]bool{}, started: map[string]bool{},
	}
}

// rebuildMoment is when the call writes.
type rebuildMoment string

const (
	beforeTheScans  rebuildMoment = "before the scans"
	betweenTheScans rebuildMoment = "between the scans"
	afterTheScans   rebuildMoment = "after the scans"
)

// rebuildDuring rebuilds the dispatch index while the change c of the task id is
// under way, and holds the first claim after it to what the store says. The call
// has written by then and has not got to the lines yet.
func (w *keyWorld) rebuildDuring(c change, id string, when rebuildMoment) {
	w.t.Helper()
	before := indexKeys(w.t, w.db, id)
	stopped, goOn, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var first sync.Once
	w.db.onWrite = func() {
		first.Do(func() {
			close(stopped)
			<-goOn
		})
	}
	go func() { done <- c.run(w.changeFixture, changed{id: id, cmd: worldCmd}) }()
	select {
	case <-stopped:
	case err := <-done:
		w.t.Fatalf("%s wrote nothing: %v", c.name, err)
	}
	w.rebuildWith(when, func() {
		close(goOn)
		wait.Until(w.t, wait.DefaultTimeout, "the change to be in the store", func() bool {
			return !slices.Equal(indexKeys(w.t, w.db, id), before)
		})
	})
	if err := <-done; err != nil {
		w.t.Fatalf("%s: %v", c.name, err)
	}
	w.db.onWrite = nil
}

func (w *keyWorld) rebuildWith(when rebuildMoment, write func()) {
	w.t.Helper()
	r := w.repo
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if when == beforeTheScans {
		write()
	}
	if when == betweenTheScans {
		r.betweenScans = write
		defer func() { r.betweenScans = nil }()
	}
	if err := r.rebuildLocked(); err != nil {
		w.t.Fatal(err)
	}
	if when == afterTheScans {
		write()
	}
	if next, s := w.nextLocked(), w.read(); next != "" && !s.start(next) {
		w.t.Fatalf("the first claim after the rebuild gets %s, and the store says %+v", next, s)
	}
}

// nextLocked returns the task that a claim gets which has the dispatch lock now,
// or "", and leaves everything as it is.
func (w *keyWorld) nextLocked() string {
	w.t.Helper()
	lim, err := w.db.limitsOf(context.Background(), worldCmd, countTenant)
	if err != nil {
		w.t.Fatal(err)
	}
	l := look{bucketRef: bucketRef{cmd: worldCmd, tenantID: countTenant}, view: &queueView{lim: lim}}
	l.key = l.bucketRef.key()
	for {
		w.repo.offerPostedLocked()
		h, step := w.repo.stepLocked(&l)
		if step == lookOver {
			return ""
		}
		if step == lookTook {
			key := w.repo.inflight[h.id].key
			w.repo.landLocked(h.id)
			w.repo.joinLocked(l.bucketRef, h.pendingHint, key)
			w.repo.giveBack(&h)
			return h.id
		}
	}
}

// Whatever happens to a task while a node reads its store, no other task of its
// key passes it and nothing is counted twice or forgotten. A task that comes back
// moves from the leases to the waiting ones, and a claim moves it the other way.
func TestTasksThatMoveDuringARebuild(t *testing.T) {
	t.Parallel()
	takeIt := change{"claim", func(f *changeFixture, task changed) error {
		_, _, err := f.repo.Claim(context.Background(), countWorker, []domain.Command{task.cmd}, 60, 50, 3, countTenant)
		return err
	}}
	takeManyIt := change{"batch claim", func(f *changeFixture, task changed) error {
		_, err := f.repo.ClaimMany(context.Background(), countWorker, []domain.Command{task.cmd}, 60, 3, 50, 3, countTenant)
		return err
	}}
	createIt := change{"create", func(f *changeFixture, task changed) error {
		ctx := coretask.WithConcurrency(context.Background(), "a", 0)
		_, err := f.repo.Enqueue(ctx, task.cmd, `{}`, 0, "", 5, "", "", task.id, time.Time{}, countTenant)
		return err
	}}
	start := func(w *keyWorld) { w.expectTaken(w.t, worldCmd, "a1") }
	for _, from := range []struct {
		state   string
		enter   func(w *keyWorld)
		task    string
		changes []change
	}{
		{"ready", func(*keyWorld) {}, "a1", []change{takeIt, takeManyIt, cancelIt, deleteIt, purgeReady}},
		{"in progress", start, "a1", []change{
			completeIt, failIt, batchIt, lastNackIt, nackIt, nackLater, deferIt, takeBackIt, expired(sweepIt), expired(repairIt),
		}},
		{"delayed", func(w *keyWorld) {
			start(w)
			w.run(w.t, nackLater, worldCmd, "a1")
			w.skew += time.Minute
		}, "a1", []change{moveIt, cancelIt, deleteIt, purgeDelayed}},
		{"dead", func(w *keyWorld) {
			start(w)
			w.run(w.t, lastNackIt, worldCmd, "a1")
		}, "a1", []change{requeueIt, requeueAll}},
		{"new", start, "a4", []change{createIt}},
	} {
		for _, c := range from.changes {
			for name, policy := range map[string]queuetopic.Policy{"ordered": orderedPolicy, "one per key": perKey(1), "two per key": perKey(2)} {
				for _, when := range []rebuildMoment{beforeTheScans, betweenTheScans, afterTheScans} {
					t.Run(fmt.Sprintf("%s, %s, %s, %s", from.state, c.name, name, when), func(t *testing.T) {
						t.Parallel()
						w := calmWorld(t, policy)
						w.createKeyed(t, worldCmd, inKey("a", 0, 3)...)
						from.enter(w)
						w.rebuildDuring(c, from.task, when)
						w.check()
						w.drain()
					})
				}
			}
		}
	}
}

// A claim has committed and does not know it yet, and the scan for the leases
// finds its task. The claim then grants the lease with the room and the place that
// it took, and the task counts once.
func TestRebuildFindsTheLeaseOfAClaimOnItsWay(t *testing.T) {
	t.Parallel()
	for name, claim := range bothClaims {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := calmWorld(t, perKey(1))
			leader := newWorldLeader(t, w.db)
			w.serve(w.db, w.hintCap, w.repo.clock)
			w.createKeyed(t, worldCmd, inKey("a", 0, 3)...)
			rebuilt := make(chan error, 1)
			leader.after = func() {
				leader.epoch.Add(1)
				go func() { rebuilt <- w.repo.ensureLeaderDispatch(context.Background()) }()
				wait.Until(t, wait.DefaultTimeout, "the second scan to wait for the claim", func() bool {
					if w.db.waiting.commits.TryRLock() {
						w.db.waiting.commits.RUnlock()
						return false
					}
					return true
				})
				w.db.Leases.mu.Lock()
				defer w.db.Leases.mu.Unlock()
				load := w.db.Leases.keys.loads[keyRef{queue: refOf(worldCmd, countTenant), name: "a"}]
				if _, found := w.db.Leases.m["a1"]; !found || load == nil || load.running != 2 {
					t.Errorf("the scan has found the lease: %v, and the key has %+v, want the room of the lease and that of the claim", found, load)
				}
			}
			if task := claim(w.countFixture, t, worldCmd); task == nil || task.ID != "a1" {
				t.Fatalf("claimed %+v, want a1", task)
			}
			if err := <-rebuilt; err != nil {
				t.Fatal(err)
			}
			w.check()
			w.expectTaken(t, worldCmd, "")
			w.drain()
		})
	}
}
