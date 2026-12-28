package disk

import (
	"errors"
	"testing"

	"github.com/cockroachdb/pebble"
)

func open(t *testing.T, d *Disk) *pebble.DB {
	t.Helper()
	db, err := pebble.Open("store", &pebble.Options{FS: d})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestAPowerFailureTakesWhatWasNotSynced(t *testing.T) {
	d := New(t, "store")
	syncs, tables := 0, 0
	d.OnLogSync = func() error { syncs++; return nil }
	d.OnTable = func() { tables++ }
	db := open(t, d)
	if err := errors.Join(db.Set([]byte("table"), nil, pebble.NoSync), db.Flush(), db.Set([]byte("synced"), nil, pebble.Sync)); err != nil {
		t.Fatal(err)
	}
	if syncs == 0 || tables != 1 {
		t.Errorf("%d syncs of a log and %d tables; the store has written one, and synced its log", syncs, tables)
	}
	d.FailPower()
	if err := errors.Join(db.Set([]byte("late"), nil, pebble.Sync), db.Close()); err != nil {
		t.Fatal(err)
	}
	d.RestorePower()

	db = open(t, d)
	for key, kept := range map[string]bool{"table": true, "synced": true, "late": false} {
		_, value, err := db.Get([]byte(key))
		if err == nil {
			err = value.Close()
		}
		if errors.Is(err, pebble.ErrNotFound) == kept {
			t.Errorf("%s: %v, want it there: %t", key, err, kept)
		}
	}
	// What is written from now on stays.
	if err := errors.Join(db.Set([]byte("late"), nil, pebble.Sync), db.Close()); err != nil {
		t.Fatal(err)
	}
	d.RestorePower()
	db = open(t, d)
	if _, value, err := db.Get([]byte("late")); err != nil {
		t.Errorf("a write after the power is back: %v", err)
	} else if err := value.Close(); err != nil {
		t.Error(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestASyncOfTheLogFails(t *testing.T) {
	d := New(t, "store")
	db := open(t, d)
	broken := errors.New("input/output error")
	d.OnLogSync = func() error { return broken }
	batch := db.NewBatch()
	if err := errors.Join(batch.Set([]byte("key"), nil, nil), db.ApplyNoSyncWait(batch, pebble.Sync)); err != nil {
		t.Fatal(err)
	}
	if err := batch.SyncWait(); !errors.Is(err, broken) {
		t.Errorf("the sync ended with %v", err)
	}
	if err := db.Close(); !errors.Is(err, broken) {
		t.Errorf("the store closed with %v", err)
	}
}
