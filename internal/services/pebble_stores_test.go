package services

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/repository"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

type pebbleStores struct {
	tasks   repository.TaskRepository
	results repository.ResultRepository
	outbox  *pebblestore.Outbox
}

// events returns what the store owes the webhooks of its tasks: the event of
// every task that has ended and whose callback has not arrived.
func (s pebbleStores) events(t *testing.T) []callback.Event {
	t.Helper()
	lanes, _, err := s.outbox.Lanes(callback.Lane{}, 100)
	if err != nil {
		t.Fatalf("the lanes of the outbox: %v", err)
	}
	var events []callback.Event
	for _, lane := range lanes {
		owed, _, err := s.outbox.Due(lane.Lane, time.Time{}, time.Now().Add(time.Hour), 100, func(string) bool { return false })
		if err != nil {
			t.Fatalf("the callbacks of a lane: %v", err)
		}
		for _, o := range owed {
			var event callback.Event
			if err := json.Unmarshal(o.Body, &event); err != nil {
				t.Fatalf("the event %s: %v", o.ID, err)
			}
			events = append(events, event)
		}
	}
	return events
}

func openPebbleStores(t *testing.T) pebbleStores {
	t.Helper()
	return openPebbleStoresWith(t, "exp_full_jitter")
}

// openPebbleStoresWith is openPebbleStores with a backoff policy: a base of one
// second, and at most ten.
func openPebbleStoresWith(t *testing.T, backoffPolicy string) pebbleStores {
	t.Helper()
	db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
	if err != nil {
		t.Fatalf("pebble open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tasks, err := pebblestore.OpenTaskRepository(db, time.UTC, backoffPolicy, 1, 10)
	if err != nil {
		t.Fatalf("open task repository: %v", err)
	}
	return pebbleStores{
		tasks:   tasks,
		results: pebblestore.NewResultRepository(db, time.UTC),
		outbox:  pebblestore.NewOutbox(db),
	}
}
