package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/disk"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
)

// unclosable is a node with two stores that cannot close: Pebble is writing a table of
// each, and the disk does not let it.
type unclosable struct {
	*nodeDrain
	disk *disk.Disk
	// tables and logs hold back the tables, and the syncs of the logs.
	tables, logs hold.Gate
	// broken is the error of every sync of a log.
	broken error
	// closed ends with the last store.
	closed chan struct{}
	pc     pebbleConfig
	// said is the log of the node. Read it once the node is closed.
	said bytes.Buffer
}

const (
	graceOfTest = 30 * time.Second
	lateKey     = "acknowledged before the stop"
)

// newUnclosable returns the node with a late write in each store. Only the memory of the
// process has it, unless pc says that every commit is synced.
func newUnclosable(t *testing.T, pc pebbleConfig) *unclosable {
	t.Helper()
	n := &unclosable{disk: disk.New(t, "0", "1"), closed: make(chan struct{}), pc: pc}
	n.disk.OnTable = n.tables.Wait
	n.disk.OnLogSync = func() error { n.logs.Wait(); return n.broken }
	rt := newLeaving(t, graceOfTest)
	rt.logger = slog.New(slog.NewJSONHandler(&n.said, nil))
	rt.limiter = ratelimit.NewInMemoryLimiter()
	rt.pc = pc
	rt.dbs = n.open(t)
	rt.startStorageSync()
	n.nodeDrain = &nodeDrain{rt: rt, ready: readiness.New(rt.logger), balancer: balancerTime, close: func(ctx context.Context) error {
		defer close(n.closed)
		return rt.shutdown(ctx, nil, nil)
	}}
	n.tables.Close()
	for _, db := range rt.dbs {
		n.write(t, db, "in the table")
		if _, err := db.Raw().AsyncFlush(); err != nil {
			t.Fatal(err)
		}
		n.write(t, db, "synced in the background, if at all")
	}
	// The next sync in the background comes when some time has passed, and none does
	// before the stop.
	synctest.Wait()
	for i, db := range rt.dbs {
		n.write(t, db, lateKey)
		if db.Writer().Unsynced() == pc.FsyncOnCommit {
			t.Fatalf("store %d is synced: %t; the test proves nothing", i, pc.FsyncOnCommit)
		}
	}
	if n.tables.Waiting() != len(rt.dbs) {
		t.Fatalf("%d stores write a table, want %d", n.tables.Waiting(), len(rt.dbs))
	}
	return n
}

func (n *unclosable) open(t *testing.T) []*pebblestore.DB {
	t.Helper()
	dbs := make([]*pebblestore.DB, 2)
	for i := range dbs {
		sizing := testSizing()
		sizing.Path, sizing.FS, sizing.FsyncOnCommit = strconv.Itoa(i), n.disk, n.pc.FsyncOnCommit
		var err error
		if dbs[i], err = pebblestore.Open(sizing); err != nil {
			t.Fatal(err)
		}
	}
	return dbs
}

func (n *unclosable) write(t *testing.T, db *pebblestore.DB, key string) {
	t.Helper()
	if err := db.Set([]byte(key), []byte("value")); err != nil {
		t.Fatal(err)
	}
}

// lost ends the process and its machine, starts the node again on a sound disk and
// returns the stores that do not have the late write.
func (n *unclosable) lost(t *testing.T) (stores []int) {
	t.Helper()
	n.disk.FailPower()
	n.tables.Open()
	n.logs.Open()
	<-n.closed
	n.disk.RestorePower()
	n.broken = nil
	for i, db := range n.open(t) {
		if _, err := db.Get([]byte(lateKey)); errors.Is(err, pebblestore.ErrNotFound) {
			stores = append(stores, i)
		} else if err != nil {
			t.Error(err)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}
	return stores
}

// A store waits for its tables before it closes, for longer than the process has at
// times. What the node has acknowledged is on the disk by then, whatever ends the process
// and however old the write is.
func TestAStopLosesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		hangs        bool          // a loop, so the node does not come to its stores
		signal, kill time.Duration // when a second signal comes, or something kills the process
		took         time.Duration
	}{
		"a second signal":                        {signal: time.Second, took: time.Second + hurryTime},
		"a second signal, and a loop hangs":      {signal: time.Second, took: time.Second + hurryTime, hangs: true},
		"the end of the grace period":            {took: graceOfTest},
		"the end of the period and a loop hangs": {took: graceOfTest, hangs: true},
		"killed while a store closes":            {kill: 3 * time.Second},
	} {
		for _, interval := range []int{100, 0} {
			t.Run(fmt.Sprintf("%s, syncIntervalMs %d", name, interval), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n := newUnclosable(t, pebbleConfig{SyncIntervalMS: interval})
					loop := make(chan struct{})
					if tc.hangs {
						n.rt.background(func(context.Context) func() { return func() { <-loop } })
					}
					ctx, signal := context.WithCancel(t.Context())
					defer signal()
					if tc.signal > 0 {
						time.AfterFunc(tc.signal, signal)
					}
					began := time.Now()
					stopped := make(chan error, 1)
					go func() { stopped <- n.run(ctx, &http.Server{}, "a test") }()
					if tc.kill > 0 {
						time.Sleep(tc.kill)
						close(loop)
						if lost := n.lost(t); lost != nil {
							t.Errorf("the stores %v have lost a write", lost)
						}
						if err := <-stopped; err != nil {
							t.Errorf("the stop ended with %v", err)
						}
						return
					}
					err := <-stopped
					if took := time.Since(began); took != tc.took {
						t.Errorf("the stop took %s, want %s", took, tc.took)
					}
					var unfinished *UnfinishedStopError
					var unsynced *UnsyncedStopError
					if !errors.As(err, &unfinished) || errors.As(err, &unsynced) {
						t.Errorf("the stop ended with %v, want only that the stores are not closed", err)
					}
					close(loop)
					if lost := n.lost(t); lost != nil {
						t.Errorf("the stores %v have lost a write", lost)
					}
				})
			})
		}
	}
}

// A node that syncs each commit has nothing left to sync. So its disk has nothing to do at
// the end, and nothing can be lost when it is broken.
func TestNoLastSyncWhenEachCommitIsSynced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newUnclosable(t, pebbleConfig{FsyncOnCommit: true})
		n.broken = errors.New("somebody has asked for a sync")
		began := time.Now()
		err := n.run(t.Context(), &http.Server{}, "a test")
		if took := time.Since(began); took != graceOfTest {
			t.Errorf("the stop took %s, want %s", took, graceOfTest)
		}
		var unfinished *UnfinishedStopError
		var unsynced *UnsyncedStopError
		if !errors.As(err, &unfinished) || errors.As(err, &unsynced) {
			t.Errorf("the stop ended with %v, want only that the stores are not closed", err)
		}
		if lost := n.lost(t); lost != nil {
			t.Errorf("the stores %v have lost a write", lost)
		}
	})
}

// The last sync is the one wait that a second signal does not end. The process ends as
// well when it does not come through or fails, and says what that can cost.
func TestALastSyncThatDoesNotComeThrough(t *testing.T) {
	broken := errors.New("input/output error")
	for name, tc := range map[string]struct {
		hangs, closes bool          // the sync, and the stores
		answers       time.Duration // when the disk goes on, 0 is never
		signal        time.Duration // when the second one comes
		why           error
		took          time.Duration
		told          bool // what the node waits for
	}{
		"it hangs when the grace period is over": {hangs: true, why: errSlowSync, took: graceOfTest + lastSyncTime},
		"it hangs after a second signal":         {hangs: true, signal: time.Second, why: errSlowSync, took: graceOfTest + lastSyncTime, told: true},
		"it comes late after a second signal":    {hangs: true, signal: time.Second, answers: 10 * time.Second, took: 10 * time.Second, told: true},
		"it fails":                               {why: broken, took: graceOfTest},
		"it fails, and the stores close":         {closes: true, why: broken},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newUnclosable(t, pebbleConfig{})
				loop := make(chan struct{})
				if tc.hangs {
					n.logs.Close()
					// The loop keeps the node from its stores. Their first sync would hang
					// too, and the clock of a test stands still while the last one waits for
					// the lock of that.
					n.rt.background(func(context.Context) func() { return func() { <-loop } })
				} else {
					n.broken = broken
				}
				if tc.closes {
					n.tables.Open()
				}
				if tc.answers > 0 {
					time.AfterFunc(tc.answers, n.logs.Open)
				}
				ctx, signal := context.WithCancel(t.Context())
				defer signal()
				if tc.signal > 0 {
					time.AfterFunc(tc.signal, signal)
				}
				began := time.Now()
				err := n.run(ctx, &http.Server{}, "a test")
				if took := time.Since(began); took != tc.took {
					t.Errorf("the stop took %s, want %s", took, tc.took)
				}
				var unfinished *UnfinishedStopError
				if errors.As(err, &unfinished) == tc.closes || !tc.closes && unfinished.After != tc.took {
					t.Errorf("the stop ended with %v; the stores have closed: %t", err, tc.closes)
				}
				var unsynced *UnsyncedStopError
				if errors.As(err, &unsynced) != (tc.why != nil) || !errors.Is(err, tc.why) && tc.why != nil {
					t.Errorf("the stop ended with %v, want %v", err, tc.why)
				}
				// Each line of it becomes one on the standard error.
				for line := range strings.SplitSeq(err.Error(), "\n") {
					if !strings.HasPrefix(line, "the last writes can be lost: ") && !strings.HasPrefix(line, "the server has not closed its stores") {
						t.Errorf("a line of the error that says nothing by itself: %q", line)
					}
				}
				close(loop)
				if lost := n.lost(t); (lost != nil) != (tc.why != nil) {
					t.Errorf("the stores %v have lost a write, and the stop ended with %v", lost, err)
				}
				n.checkTold(t, tc.told, began.Add(graceOfTest+lastSyncTime))
			})
		})
	}
}

// checkTold looks in the log for what a node waits for when a second signal does not end
// it. It is said once.
func (n *unclosable) checkTold(t *testing.T, want bool, until time.Time) {
	t.Helper()
	told := 0
	for line := range strings.Lines(n.said.String()) {
		var entry struct {
			Level, Step, Msg string
			TookMs           int64
			Until            time.Time
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if entry.Step != "sync" {
			continue
		}
		told++
		if entry.Level != "WARN" || !entry.Until.Equal(until) || entry.TookMs != silentTime.Milliseconds() || !strings.Contains(entry.Msg, "another signal") {
			t.Errorf("the log says %s, want a warning after %s about a wait until %s", line, silentTime, until)
		}
	}
	if (told == 1) != want || told > 1 {
		t.Errorf("the log says %d times what the node waits for, want it once: %t\n%s", told, want, &n.said)
	}
}
