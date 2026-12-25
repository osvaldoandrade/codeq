package services

import (
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

type pebbleStores struct {
	tasks   repository.TaskRepository
	results repository.ResultRepository
	subs    repository.SubscriptionRepository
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
	// As in a cluster in which every node runs this version.
	db.SetFinishedIndex(func() error { return nil })
	tasks, err := pebblestore.OpenTaskRepository(db, time.UTC, backoffPolicy, 1, 10)
	if err != nil {
		t.Fatalf("open task repository: %v", err)
	}
	return pebbleStores{
		tasks:   tasks,
		results: pebblestore.NewResultRepository(db, time.UTC),
		subs:    pebblestore.NewSubscriptionRepository(db, time.UTC),
	}
}
