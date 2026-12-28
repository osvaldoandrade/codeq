package walsync

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/testutil/disk"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const storeDir = "store"

// oneStore is a disk with the directory of one store.
type oneStore struct{ *disk.Disk }

func newDisk(t *testing.T) oneStore {
	t.Helper()
	return oneStore{disk.New(t, storeDir)}
}

func (d oneStore) open(t *testing.T, logger pebble.Logger) *pebble.DB {
	t.Helper()
	db, err := pebble.Open(storeDir, &pebble.Options{FS: d, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// afterPowerLoss closes the store without a last sync, drops everything that
// never reached the disk, and returns the entries the next start finds.
func (d oneStore) afterPowerLoss(t *testing.T, w *Writer) []int {
	t.Helper()
	d.FailPower()
	if err := errors.Join(w.Close(), w.DB().Close()); err != nil {
		t.Fatal(err)
	}
	d.RestorePower()
	d.OnLogSync = nil
	db := d.open(t, quiet{})
	defer db.Close()
	var found []int
	it, err := db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for ok := it.First(); ok; ok = it.Next() {
		var n int
		if _, err := fmt.Sscanf(string(it.Key()), "entry/%d", &n); err != nil {
			t.Fatal(err)
		}
		found = append(found, n)
	}
	return found
}

type quiet struct{}

func (quiet) Infof(string, ...any)           {}
func (quiet) Fatalf(format string, a ...any) { panic(fmt.Sprintf(format, a...)) }

func key(n int) []byte { return fmt.Appendf(nil, "entry/%06d", n) }

func commit(t *testing.T, w *Writer, entries ...int) {
	t.Helper()
	for _, n := range entries {
		if err := w.Set(key(n), nil); err != nil {
			t.Fatal(err)
		}
	}
}

func upTo(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

func ignore(int, time.Duration, error) {}

func ignoreDisk() {}

// handClock stands still until the test lets time pass.
type handClock struct {
	mu    sync.Mutex
	time  time.Time
	asked chan time.Duration // the pauses the Loop asked for
	tick  chan time.Time
}

func newClock() *handClock {
	return &handClock{time: time.Unix(1e9, 0), asked: make(chan time.Duration, 1024), tick: make(chan time.Time)}
}

func (c *handClock) clock() clock {
	return clock{c.now, func(d time.Duration) <-chan time.Time { c.asked <- d; return c.tick }}
}

func (c *handClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.time
}

func (c *handClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.time = c.time.Add(d)
}

// awaitPause waits until the Loop has begun what is due and pauses. It
// returns for how long.
func (c *handClock) awaitPause(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.asked:
		return d
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("the Loop does not pause")
		return 0
	}
}

// end lets the last d of a pause pass and ends it.
func (c *handClock) end(t *testing.T, d time.Duration) {
	t.Helper()
	c.pass(d)
	select {
	case c.tick <- time.Time{}:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("the Loop does not wait for its timer")
	}
}

// ends tells of the syncs of a Loop that are over, and how long they took. A
// test that drives the clock waits for them before it lets time pass: until
// then the time would count as the disk's.
type ends chan time.Duration

func (e ends) observe(_ int, took time.Duration, _ error) { e <- took }

func (e ends) await(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-e:
		return d
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("no sync ended")
		return 0
	}
}

// awaitSynced waits until a sync has covered every commit made so far.
func awaitSynced(t *testing.T, w *Writer) {
	t.Helper()
	wait.Until(t, wait.DefaultTimeout, "a sync", func() bool { return !w.Unsynced() })
	// The mark is cleared when the sync begins, under this lock.
	w.syncing.Lock()
	defer w.syncing.Unlock()
}

// Every way to commit is known: synced at once by a durable Writer, noted by
// any other. Both are held against a power loss right after the commit.
func TestEveryCommitIsSyncedOrNoted(t *testing.T) {
	commits := map[string]func(w *Writer) error{
		"set":          func(w *Writer) error { return w.Set(key(1), nil) },
		"delete":       func(w *Writer) error { return w.Delete(key(2)) },
		"delete range": func(w *Writer) error { return w.DeleteRange(key(2), key(3)) },
		"batch": func(w *Writer) error {
			b := w.DB().NewBatch()
			defer b.Close()
			return errors.Join(b.Set(key(1), nil, nil), w.Commit(b))
		},
	}
	for name, run := range commits {
		for _, durable := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, durable=%v", name, durable), func(t *testing.T) {
				d := newDisk(t)
				w := NewWriter(d.open(t, quiet{}), durable)
				commit(t, w, 2)
				if err := w.Sync(ignoreDisk); err != nil {
					t.Fatal(err)
				}
				if err := run(w); err != nil {
					t.Fatal(err)
				}
				if w.Durable() != durable || w.Unsynced() == durable {
					t.Fatalf("Durable() = %v, Unsynced() = %v", w.Durable(), w.Unsynced())
				}
				before, after := []int{2}, []int{1, 2}
				if strings.HasPrefix(name, "delete") {
					after = nil
				}
				want := before // the commit is lost
				if durable {
					want = after
				}
				if got := d.afterPowerLoss(t, w); !slices.Equal(got, want) {
					t.Fatalf("the store holds %v after a power loss, want %v", got, want)
				}
			})
		}
	}
}

func TestAFailedCommitIsReported(t *testing.T) {
	d := newDisk(t)
	if err := d.open(t, quiet{}).Close(); err != nil {
		t.Fatal(err)
	}
	db, err := pebble.Open(storeDir, &pebble.Options{FS: d, Logger: quiet{}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, durable := range []bool{true, false} {
		w := NewWriter(db, durable)
		b := db.NewBatch()
		for name, err := range map[string]error{
			"set": w.Set(key(1), nil), "delete": w.Delete(key(1)), "delete range": w.DeleteRange(key(1), key(2)),
			"batch": errors.Join(b.Set(key(1), nil, nil), w.Commit(b)),
		} {
			if !errors.Is(err, pebble.ErrReadOnly) {
				t.Errorf("%s, durable=%v: %v, want the error of the store", name, durable, err)
			}
		}
	}
}

// The mark must not be there while the commit is still on its way into the log:
// a sync could clear it and miss the commit, which nothing would sync later.
// Pebble tells in the middle of a commit that it begins a new log.
func TestTheMarkComesAfterTheCommit(t *testing.T) {
	value := make([]byte, 40<<10)
	for name, run := range map[string]func(w *Writer) error{
		"set": func(w *Writer) error { return w.Set(key(1), value) },
		"batch": func(w *Writer) error {
			b := w.DB().NewBatch()
			defer b.Close()
			return errors.Join(b.Set(key(1), value, nil), w.Commit(b))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var w *Writer
			during := []bool{}
			db, err := pebble.Open(storeDir, &pebble.Options{
				FS: vfs.NewMem(), Logger: quiet{}, MemTableSize: 128 << 10,
				EventListener: &pebble.EventListener{WALCreated: func(pebble.WALCreateInfo) {
					if w != nil {
						during = append(during, w.Unsynced())
					}
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			w = NewWriter(db, false)
			for range 12 {
				if err := errors.Join(w.Sync(ignoreDisk), run(w)); err != nil {
					t.Fatal(err)
				}
				if !w.Unsynced() {
					t.Fatal("the commit was not noted")
				}
			}
			if len(during) == 0 || slices.Contains(during, true) {
				t.Fatalf("Unsynced() in the middle of a commit: %v, want false every time", during)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The bug (#837): nothing else is written, and the acknowledged write stays in
// memory. With a Loop it is on the disk without another commit.
func TestAQuietStoreIsSynced(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(fmt.Sprintf("loop=%v", synced), func(t *testing.T) {
			d := newDisk(t)
			w := NewWriter(d.open(t, quiet{}), false)
			var want []int
			if synced {
				l := Start(time.Millisecond, ignore, w)
				defer l.Stop()
				commit(t, w, 1)
				awaitSynced(t, w)
				want = []int{1}
			} else {
				commit(t, w, 1)
			}
			if got := d.afterPowerLoss(t, w); !slices.Equal(got, want) {
				t.Fatalf("the store holds %v after a power loss, want %v", got, want)
			}
		})
	}
}

// Whenever power goes, the commits that are lost were made after the last
// round began: one interval bounds the loss. The timer is the test's, so that
// an interval is exactly the commits between two ticks.
func TestAnIntervalBoundsTheLoss(t *testing.T) {
	const interval, burst, rounds = 100 * time.Millisecond, 7, 6
	for cut := range rounds {
		for _, ticked := range []bool{false, true} {
			t.Run(fmt.Sprintf("round %d, ticked=%v", cut, ticked), func(t *testing.T) {
				d, c, synced := newDisk(t), newClock(), make(ends, 1024)
				w := NewWriter(d.open(t, quiet{}), false)
				l := start(interval, synced.observe, c.clock(), w)
				defer l.Stop()

				last := 1
				commit(t, w, last) // begins the first round at once
				if got := c.awaitPause(t); got != interval {
					t.Fatalf("paused for %s, want %s", got, interval)
				}
				synced.await(t)
				covered := last
				for round := range cut + 1 {
					for range burst {
						last++
						commit(t, w, last)
					}
					if !w.Unsynced() {
						t.Fatal("a sync ran inside the interval")
					}
					if round == cut && !ticked {
						break
					}
					c.end(t, interval)
					c.awaitPause(t)
					synced.await(t)
					covered = last
				}
				got := d.afterPowerLoss(t, w)
				if !slices.Equal(got, upTo(covered)) {
					t.Fatalf("after %d commits, %d of them before the last tick, the store holds %v", last, covered, got)
				}
				if lost := last - len(got); lost > burst || (lost == 0) != ticked {
					t.Fatalf("%d commits lost, an interval has %d", lost, burst)
				}
			})
		}
	}
}

// A synced store costs nothing: no sync, and not even a timer.
func TestNothingRunsWhileEverythingIsSynced(t *testing.T) {
	d, c, synced := newDisk(t), newClock(), make(ends, 1024)
	var syncs atomic.Int64
	d.OnLogSync = func() error { syncs.Add(1); return nil }
	w := NewWriter(d.open(t, quiet{}), false)
	l := start(time.Second, synced.observe, c.clock(), w)
	for i := range 3 {
		commit(t, w, i+1)
		// The Loop is idle, so the commit starts a round without a tick.
		pause := c.awaitPause(t)
		synced.await(t)
		c.end(t, pause) // and there is nothing to sync
	}
	l.Stop()
	if n := len(c.asked); n != 0 {
		t.Errorf("the Loop asked for %d more timers", n)
	}
	if err := errors.Join(w.SyncRest(), w.Close()); err != nil {
		t.Fatal(err)
	}
	if n := syncs.Load(); n != 3 {
		t.Errorf("%d syncs for 3 commits, each followed by silence", n)
	}
	if err := w.DB().Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStartCoversEarlierCommits(t *testing.T) {
	d := newDisk(t)
	w := NewWriter(d.open(t, quiet{}), false)
	commit(t, w, 1, 2, 3)
	l := Start(time.Hour, ignore, w)
	defer l.Stop()
	awaitSynced(t, w)
	if got := d.afterPowerLoss(t, w); !slices.Equal(got, upTo(3)) {
		t.Fatalf("the store holds %v", got)
	}
}

// slowSyncs has every sync of the log wait at the gate.
func slowSyncs(d oneStore) *hold.Gate {
	gate := &hold.Gate{}
	d.OnLogSync = func() error { gate.Wait(); return nil }
	return gate
}

// A disk that takes long to sync delays no commit, and what is committed
// meanwhile is synced in the next round.
func TestCommitsDoNotWaitForASync(t *testing.T) {
	d := newDisk(t)
	gate, c, synced := slowSyncs(d), newClock(), make(ends, 1024)
	w := NewWriter(d.open(t, quiet{}), false)
	l := start(time.Second, synced.observe, c.clock(), w)
	gate.Close()
	commit(t, w, 1)
	wait.Until(t, wait.DefaultTimeout, "the sync to be held", func() bool { return gate.Waiting() == 1 })
	const more = 3000 // several blocks of the log
	for n := 2; n <= more; n++ {
		if err := w.Set(key(n), nil); err != nil {
			t.Fatal(err)
		}
	}
	if gate.Waiting() != 1 {
		t.Fatal("the sync ended before the commits; the test proves nothing")
	}
	gate.Open()
	synced.await(t)
	c.end(t, c.awaitPause(t))
	synced.await(t)
	l.Stop()
	if got := d.afterPowerLoss(t, w); !slices.Equal(got, upTo(more)) {
		t.Fatalf("%d of %d commits after a power loss", len(got), more)
	}
}

// The period is ten times what the slowest sync since the last round took, or
// has taken so far.
func TestTheDiskSetsThePeriod(t *testing.T) {
	const ms = time.Millisecond
	c := newClock()
	l := &Loop{interval: 100 * ms, clock: c.clock(), onDisk: make([]time.Time, 2)}
	expect := func(want time.Duration, when string) {
		t.Helper()
		if got := l.period(c.now()); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
	}
	expect(100*ms, "before the first sync")
	l.syncBegan(0)
	c.pass(10 * ms)
	expect(100*ms, "a sync is on the disk for 10 ms")
	c.pass(ms)
	expect(110*ms, "for 11 ms")
	l.syncEnded(0)
	c.pass(50 * ms)
	expect(110*ms, "it ended after 11 ms")
	l.syncBegan(1)
	c.pass(5 * ms)
	expect(110*ms, "another one is on the disk for 5 ms")
	l.syncEnded(1)
	expect(110*ms, "it ended after 5 ms")

	l.syncBegan(0)
	l.syncBegan(1)
	c.pass(20 * ms)
	l.syncEnded(0)
	c.pass(20 * ms)
	expect(400*ms, "one of two is on the disk for 40 ms")
	l.startRound()
	expect(400*ms, "a round began, and it still is")
	l.syncEnded(1)
	l.syncBegan(1)
	c.pass(ms)
	l.syncEnded(1)
	expect(400*ms, "it ended, and a fast one of the same store followed")
	l.startRound()
	expect(100*ms, "a round later")
	if took := l.syncEnded(1); took != 0 {
		t.Errorf("a sync that failed before it reached the disk took %s", took)
	}
}

// A store without unsynced commits takes no part in a round. Told to sync, it
// would do so with its next commit, however short the time since the last one.
func TestARoundIsForUnsyncedStores(t *testing.T) {
	writers := []*Writer{NewWriter(nil, false), NewWriter(nil, false)}
	l := &Loop{writers: writers, due: []chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}}
	if l.startRound() || len(l.due[0])+len(l.due[1]) != 0 {
		t.Error("a round began although every store is synced")
	}
	writers[1].unsynced.Store(true)
	if !l.startRound() || len(l.due[0]) != 0 || len(l.due[1]) != 1 {
		t.Errorf("the synced store got %d requests to sync, the other one %d", len(l.due[0]), len(l.due[1]))
	}
}

// A slow disk is left alone for ten times as long as it took, by every store,
// and nothing is synced while it is still busy.
func TestASlowDiskIsSyncedLessOften(t *testing.T) {
	const interval = 100 * time.Millisecond
	slow, other := newDisk(t), newDisk(t)
	gate, c := slowSyncs(slow), newClock()
	a, b := NewWriter(slow.open(t, quiet{}), false), NewWriter(other.open(t, quiet{}), false)
	synced := make(ends, 1024)
	l := start(interval, synced.observe, c.clock(), a, b)
	gate.Close()
	commit(t, a, 1)
	wait.Until(t, wait.DefaultTimeout, "the sync to be on the disk", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return gate.Waiting() == 1 && !l.onDisk[0].IsZero()
	})
	unsynced := func(when string) {
		t.Helper()
		if !a.Unsynced() || !b.Unsynced() {
			t.Fatalf("%s: a store was synced", when)
		}
	}
	expect := func(want time.Duration) {
		t.Helper()
		if got := c.awaitPause(t); got != want {
			t.Fatalf("paused for %s, want %s", got, want)
		}
	}
	expect(interval)
	commit(t, a, 2)
	commit(t, b, 1)

	c.end(t, interval) // the sync is still on the disk after 100 ms
	expect(9 * interval)
	unsynced("while the disk is busy")

	c.pass(50 * time.Millisecond)
	gate.Open()
	if took := synced.await(t); took != 150*time.Millisecond {
		t.Fatalf("the sync took %s, want 150ms", took)
	}
	c.end(t, 850*time.Millisecond) // 1 s after the round began
	expect(500 * time.Millisecond)
	unsynced("before ten times 150 ms are over")

	c.end(t, 500*time.Millisecond)
	expect(interval)
	synced.await(t)
	synced.await(t)
	l.Stop()
	for i, w := range []*Writer{a, b} {
		if got := []oneStore{slow, other}[i].afterPowerLoss(t, w); !slices.Equal(got, upTo(2-i)) {
			t.Errorf("store %d holds %v", i, got)
		}
	}
}

// Pebble stops the writes of a store whose flushes fall behind, and a sync of
// it waits like any commit. That is not the disk's time, and no reason to leave
// the other stores unsynced.
func TestAStalledStoreDoesNotHoldBackTheOthers(t *testing.T) {
	stalled, healthy := newDisk(t), newDisk(t)
	flushes := &hold.Gate{}
	flushes.Close()
	stalled.OnTable = flushes.Wait
	var stopped atomic.Bool
	db, err := pebble.Open(storeDir, &pebble.Options{
		FS: stalled, Logger: quiet{}, MemTableSize: 128 << 10,
		EventListener: &pebble.EventListener{
			WriteStallBegin: func(pebble.WriteStallBeginInfo) { stopped.Store(true) },
			WriteStallEnd:   func() { stopped.Store(false) },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, b := NewWriter(db, false), NewWriter(healthy.open(t, quiet{}), false)
	const entries = 20
	committed := make(chan error, 1)
	go func() {
		var err error
		for n := range entries {
			err = errors.Join(err, a.Set(key(n+1), make([]byte, 40<<10)))
		}
		committed <- err
	}()
	wait.Until(t, wait.DefaultTimeout, "Pebble to stop the writes", stopped.Load)

	l := Start(time.Millisecond, ignore, a, b)
	syncing := func() bool {
		if a.syncing.TryLock() {
			a.syncing.Unlock()
			return false
		}
		return true
	}
	wait.Until(t, wait.DefaultTimeout, "a sync of the stalled store", syncing)
	for n := range 5 {
		commit(t, b, n+1)
		awaitSynced(t, b)
	}
	if !stopped.Load() || !syncing() {
		t.Fatal("the store was not stalled; the test proves nothing")
	}
	flushes.Open()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	awaitSynced(t, a)
	l.Stop()
	if got := stalled.afterPowerLoss(t, a); !slices.Equal(got, upTo(entries)) {
		t.Errorf("the stalled store holds %v", got)
	}
	if got := healthy.afterPowerLoss(t, b); !slices.Equal(got, upTo(5)) {
		t.Errorf("the healthy store holds %v", got)
	}
}

// fatal records what would have ended the process.
type fatal struct {
	quiet
	mu     sync.Mutex
	reason string
}

func (f *fatal) Fatalf(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reason = fmt.Sprintf(format, a...)
}

func (f *fatal) said() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reason
}

// A sync that fails is reported, and then ends the process: Pebble would go
// on taking commits into a log that no longer reaches the disk.
func TestAFailedSyncIsReportedAndEndsTheProcess(t *testing.T) {
	broken := errors.New("input/output error")
	d := newDisk(t)
	var failing atomic.Bool
	d.OnLogSync = func() error {
		if failing.Load() {
			return broken
		}
		return nil
	}
	end := &fatal{}
	w := NewWriter(d.open(t, end), false)
	type report struct {
		store int
		err   error
		ended string
	}
	reports := make(chan report, 1024)
	c := newClock()
	l := start(time.Second, func(store int, _ time.Duration, err error) {
		reports <- report{store, err, end.said()}
	}, c.clock(), w)
	commit(t, w, 1)
	if r := <-reports; r.err != nil || r.store != 0 {
		t.Fatalf("first sync: %+v", r)
	}
	c.end(t, c.awaitPause(t))

	failing.Store(true)
	commit(t, w, 2)
	r := <-reports
	if !errors.Is(r.err, broken) {
		t.Fatalf("reported %v, want the disk's error", r.err)
	}
	if r.ended != "" {
		t.Fatalf("the process ended before the failure was reported: %s", r.ended)
	}
	wait.Until(t, wait.DefaultTimeout, "the end of the process", func() bool { return end.said() != "" })
	if !strings.Contains(end.said(), broken.Error()) {
		t.Errorf("the process ends with %q, which does not name the error", end.said())
	}
	l.Stop()
	if !w.Unsynced() {
		t.Error("the store counts as synced after a failed sync")
	}
}

// Stop returns when nothing syncs any more, so that the stores can be closed.
func TestStopWaitsForTheRunningSync(t *testing.T) {
	d := newDisk(t)
	gate, reported := slowSyncs(d), atomic.Bool{}
	w := NewWriter(d.open(t, quiet{}), false)
	l := Start(time.Millisecond, func(int, time.Duration, error) { reported.Store(true) }, w)
	gate.Close()
	commit(t, w, 1)
	wait.Until(t, wait.DefaultTimeout, "the sync to be held", func() bool { return gate.Waiting() == 1 })
	// The delay gives a Stop that does not wait the time to return early. One
	// that waits passes with any delay.
	time.AfterFunc(20*time.Millisecond, gate.Open)
	l.Stop()
	if !reported.Load() {
		t.Fatal("Stop returned during a sync")
	}
}

// The store must not be closed under a sync, and no sync may follow its close. Nothing
// counts as synced before the sync has ended either.
func TestTheRunningSyncEndsFirst(t *testing.T) {
	for name, settle := range map[string]func(*Writer) error{"SyncRest": (*Writer).SyncRest, "Close": (*Writer).Close} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			gate := &hold.Gate{}
			var ended atomic.Bool
			d.OnLogSync = func() error {
				gate.Wait()
				ended.Store(true)
				return nil
			}
			w := NewWriter(d.open(t, quiet{}), false)
			l := Start(time.Millisecond, ignore, w)
			gate.Close()
			commit(t, w, 1)
			wait.Until(t, wait.DefaultTimeout, "the sync to be held", func() bool { return gate.Waiting() == 1 })
			// The delay gives one that does not wait the time to return early. One that
			// waits passes with any delay.
			time.AfterFunc(20*time.Millisecond, gate.Open)
			if err := settle(w); err != nil {
				t.Fatal(err)
			}
			if !ended.Load() {
				t.Fatal("it returned during a sync")
			}
			if err := errors.Join(w.Close(), w.DB().Close()); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(w.Sync(ignoreDisk), w.SyncRest()); err != nil { // would panic on the closed store
				t.Fatal(err)
			}
			w.giveUp()
			l.Stop()
		})
	}
}

// Closing a store can take longer than its process has, so nothing is left for it to
// sync once its Writer is closed.
func TestNothingIsLeftForTheCloseOfTheStore(t *testing.T) {
	for name, settle := range map[string]func(*Writer) error{"SyncRest": (*Writer).SyncRest, "Close": (*Writer).Close} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			w := NewWriter(d.open(t, quiet{}), false)
			commit(t, w, upTo(500)...)
			if err := settle(w); err != nil {
				t.Fatal(err)
			}
			if got := d.afterPowerLoss(t, w); !slices.Equal(got, upTo(500)) {
				t.Fatalf("the store holds %d of 500 commits", len(got))
			}
		})
	}
}

// Pebble's log does not recover from a failed sync. Whoever asks later gets the same
// error, also when the Writer is closed, and Pebble is not asked again.
func TestAFailedSyncIsRemembered(t *testing.T) {
	broken := errors.New("input/output error")
	d := newDisk(t)
	var syncs atomic.Int64
	d.OnLogSync = func() error { syncs.Add(1); return broken }
	w := NewWriter(d.open(t, quiet{}), false)
	commit(t, w, 1)
	for i, settle := range []func() error{w.SyncRest, func() error { return w.Sync(ignoreDisk) }, w.Close, w.SyncRest} {
		if err := settle(); !errors.Is(err, broken) {
			t.Errorf("call %d returned %v, want the disk's error", i+1, err)
		}
	}
	if n := syncs.Load(); n != 1 {
		t.Errorf("the log was synced %d times", n)
	}
	if err := w.DB().Close(); !errors.Is(err, broken) {
		t.Errorf("the store closed with %v, want the disk's error", err)
	}
}

// A commit and the start of a sync race all the time. Whichever comes first,
// no commit may end up unsynced and unnoticed.
func TestNoCommitEscapesTheSync(t *testing.T) {
	const writers, each = 8, 400
	for range 5 {
		d := newDisk(t)
		w := NewWriter(d.open(t, quiet{}), false)
		stop, syncs := make(chan struct{}), make(chan error)
		go func() {
			var err error
			for {
				err = errors.Join(err, w.Sync(ignoreDisk))
				select {
				case <-stop:
					syncs <- err
					return
				default:
				}
			}
		}()
		var running sync.WaitGroup
		for i := range writers {
			running.Add(1)
			go func() {
				defer running.Done()
				for n := range each {
					if err := w.Set(key(i*each+n+1), nil); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		running.Wait()
		close(stop)
		err := <-syncs
		if w.Unsynced() { // what the Loop goes by
			err = errors.Join(err, w.Sync(ignoreDisk))
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := d.afterPowerLoss(t, w); !slices.Equal(got, upTo(writers*each)) {
			t.Fatalf("%d of %d commits after a power loss, and none was marked", len(got), writers*each)
		}
	}
}

// A commit made around the Writer without a sync is lost to a crash however
// much later it comes. It takes pebble.NoSync, or options of its own, to make
// one: no production code outside this package may name them.
func TestNobodyCommitsAroundTheWriter(t *testing.T) {
	files := token.NewFileSet()
	checked := 0
	for _, root := range []string{"../../../internal", "../../../pkg", "../../../cmd"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			if filepath.Base(filepath.Dir(path)) == "walsync" {
				return nil
			}
			parsed, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			checked++
			ast.Inspect(parsed, func(n ast.Node) bool {
				if s, ok := n.(*ast.SelectorExpr); ok && (s.Sel.Name == "NoSync" || s.Sel.Name == "WriteOptions") {
					t.Errorf("%s: %s; commit through the store's walsync.Writer", files.Position(s.Pos()), s.Sel.Name)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 100 {
		t.Fatalf("only %d files checked", checked)
	}
}
