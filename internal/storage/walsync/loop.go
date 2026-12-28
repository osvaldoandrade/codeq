package walsync

import (
	"sync"
	"time"
)

// Observer hears of every sync a Loop made: of which store, by its place in
// the list given to Start, how long the disk took for it, and its error.
type Observer func(store int, took time.Duration, err error)

// periodFactor keeps the syncs to a tenth of the time on any disk: from the
// start of a round to that of the next it takes at least so many times as long
// as the round took. The disk has the flushes and compactions of Pebble to sync
// as well, and when they fall behind Pebble stops every write.
const periodFactor = 10

// Loop syncs the stores that have unsynced commits.
//
// The first unsynced commit starts a round at once. The next round starts an
// interval later at the earliest, or periodFactor times what this one takes the
// disk if that is longer. So a commit on a quiet server is on the disk as soon as
// the disk allows, a busy store is synced once per interval, and a crash can
// take what was committed since the last complete round began. While every
// store is synced the Loop sleeps.
//
// One timer serves all stores of the process, so that their syncs reach the
// disk together, which costs it less than one after the other. Each store syncs
// in a goroutine of its own, because one whose writes Pebble has stopped must
// not hold back the others.
type Loop struct {
	interval time.Duration
	writers  []*Writer
	observe  Observer
	clock    clock

	wake chan struct{}   // holds a token once a store has something to sync
	due  []chan struct{} // holds a token when the store of that place has to sync

	mu      sync.Mutex
	onDisk  []time.Time   // since when the sync of a store is on the disk; zero when none is
	slowest time.Duration // the longest time on the disk of a sync that ended since the last round began

	stop    chan struct{}
	running sync.WaitGroup
}

// clock is where a Loop takes the time from. Tests drive one by hand.
type clock struct {
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
}

// Start syncs the stores of the writers from now on, commits made before
// included. interval must be positive. A Writer belongs to one Loop.
func Start(interval time.Duration, observe Observer, writers ...*Writer) *Loop {
	return start(interval, observe, clock{time.Now, time.After}, writers...)
}

func start(interval time.Duration, observe Observer, clock clock, writers ...*Writer) *Loop {
	l := &Loop{
		interval: interval, writers: writers, observe: observe, clock: clock,
		wake: make(chan struct{}, 1), due: make([]chan struct{}, len(writers)),
		onDisk: make([]time.Time, len(writers)), stop: make(chan struct{}),
	}
	l.running.Add(len(writers) + 1)
	for i, w := range writers {
		l.due[i] = make(chan struct{}, 1)
		w.loop.Store(l)
		// goroutine: ends at Stop, after the sync it is in.
		go l.syncWhenDue(i)
	}
	// goroutine: ends at Stop.
	go l.schedule()
	return l
}

// Stop ends the Loop after the syncs that are running. It leaves later commits
// to the Close of their Writer, which syncs them.
func (l *Loop) Stop() {
	close(l.stop)
	l.running.Wait()
}

func (l *Loop) wakeUp() {
	select {
	case l.wake <- struct{}{}:
	default: // it wakes up already
	}
}

func (l *Loop) schedule() {
	defer l.running.Done()
	var last time.Time // when the last round began; the zero time is long ago
	for {
		next := l.wake
		var pause <-chan time.Time
		now := l.clock.now()
		if left := l.period(now) - now.Sub(last); left > 0 {
			next, pause = nil, l.clock.after(left)
		} else if l.startRound() {
			last = now
			continue
		}
		select {
		case <-l.stop:
			return
		case <-next:
		case <-pause:
		}
	}
}

// period is the time from the start of the last round to that of the next, as
// far as it is known now: it grows with a sync that is still on the disk.
func (l *Loop) period(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	slowest := l.slowest
	for _, since := range l.onDisk {
		if !since.IsZero() {
			slowest = max(slowest, now.Sub(since))
		}
	}
	return max(l.interval, periodFactor*slowest)
}

// startRound has every store with unsynced commits sync, and reports whether
// there was one. A store that is still in its last sync takes the token
// afterwards. The period of the syncs that have ended is over.
func (l *Loop) startRound() bool {
	l.mu.Lock()
	l.slowest = 0
	l.mu.Unlock()
	found := false
	for i, w := range l.writers {
		if !w.Unsynced() {
			continue
		}
		found = true
		select {
		case l.due[i] <- struct{}{}:
		default: // it is due already
		}
	}
	return found
}

func (l *Loop) syncWhenDue(store int) {
	defer l.running.Done()
	w := l.writers[store]
	for {
		select {
		case <-l.stop:
			return
		case <-l.due[store]:
		}
		if !w.Unsynced() {
			continue // the sync before this one covered everything
		}
		err := w.Sync(func() { l.syncBegan(store) })
		l.observe(store, l.syncEnded(store), err)
		if err != nil {
			w.giveUp()
		}
	}
}

// syncBegan notes that the sync of a store is on the disk from now on.
func (l *Loop) syncBegan(store int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onDisk[store] = l.clock.now()
}

// syncEnded returns how long the sync of a store was on the disk: not at all
// when it failed before.
func (l *Loop) syncEnded(store int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	since := l.onDisk[store]
	if since.IsZero() {
		return 0
	}
	l.onDisk[store] = time.Time{}
	took := l.clock.now().Sub(since)
	l.slowest = max(l.slowest, took)
	return took
}
