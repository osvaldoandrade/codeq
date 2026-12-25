package pebble

import (
	"context"
	"errors"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Close waits for background work that is already reading Pebble and refuses
// new work afterwards, so a leadership rebuild racing shutdown can never
// iterate a closed Pebble.
func TestCloseWaitsForRunningBackgroundWork(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- db.runOpen(func() {
			close(started)
			<-release
			// Still open: reading must work while Close waits.
			if _, e := db.Has([]byte(namespace + "probe")); e != nil {
				t.Errorf("read during close: %v", e)
			}
		})
	}()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while background work was still reading")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if !<-ran {
		t.Fatal("running work reported as refused")
	}
	if err = <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := db.WhileOpen(func(*pebbledb.DB) error { t.Error("work ran after Close"); return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("WhileOpen after Close = %v", err)
	}
	if db.runOpen(func() { t.Error("work ran after Close") }) {
		t.Fatal("runOpen accepted work after Close")
	}
}

// The readiness probe reads the store while requests are served, also during
// shutdown. A closed store must be an error: Pebble panics on a read after
// Close.
func TestHealthReportsAClosedStoreInsteadOfPanicking(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Health(t.Context()); err != nil {
		t.Fatalf("Health of an open store: %v", err)
	}
	// The key Health reads may exist; the store is healthy all the same.
	if err = db.WhileOpen(func(store *pebbledb.DB) error { return store.Set(healthKey, []byte("x"), pebbledb.NoSync) }); err != nil {
		t.Fatal(err)
	}
	if err = db.Health(t.Context()); err != nil {
		t.Fatalf("Health with the probe key present: %v", err)
	}
	if err = db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err = db.Health(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Health after Close = %v, want ErrClosed", err)
	}
	var unopened *DB
	if err = unopened.Health(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Health of a nil store = %v, want ErrClosed", err)
	}
}

// TestTheReaperIsWaitedFor: a tick that has begun is finished before wait
// returns, and none begins after the loops were told to stop.
func TestTheReaperIsWaitedFor(t *testing.T) {
	f := newChangeFixture(t)
	last := f.expiredDelivery(t, "last-delivery", 1)
	entered, release := make(chan struct{}), make(chan struct{})
	reaper := NewReaper(f.db, time.UTC, nil, ReaperOptions{
		LeaseInterval: time.Millisecond,
		DLQCallback: func(context.Context, domain.Task, domain.ResultRecord) {
			close(entered)
			<-release
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := reaper.Start(ctx)
	<-entered
	cancel()
	ended := make(chan struct{})
	go func() { stopped(); close(ended) }()
	select {
	case <-ended:
		t.Fatal("the wait was over in the middle of a tick")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-ended
	if got := f.stored(t, last.id); got.Status != domain.StatusFailed {
		t.Fatalf("the task of the tick is %+v", got)
	}
}
