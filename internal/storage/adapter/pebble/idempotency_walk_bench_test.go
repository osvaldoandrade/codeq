//go:build bench

package pebble

import (
	"bytes"
	"testing"

	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
)

// TestKeyWalkBench measures what the walk over the idempotency keys costs the creates
// and the claims beside it (#928). The store holds a million keys of tasks that are gone.
//
// In the first part the creates bring no keys, so the walk goes at its normal pace. In
// the second one each of them brings a key, and the walk has to gain on them.
//
//	go test -tags=bench -v -run TestKeyWalkBench -count=1 -timeout=20m ./internal/storage/adapter/pebble
//
// It prints figures, and fails only when the walk did not do its work.
func TestKeyWalkBench(t *testing.T) {
	t.Run("no keys", func(t *testing.T) { benchKeyWalk(t, false, 60) })
	t.Run("keys", func(t *testing.T) { benchKeyWalk(t, true, 15) })
}

func benchKeyWalk(t *testing.T, keyed bool, pairs int) {
	t.Helper()
	const gone = 1_000_000
	db := openBenchDB(t)
	plantKeys(t, db, gone, func(int) string { return coretask.TenantIdempotencyKey(keyTenant, uuid.NewString()) })
	if err := db.Raw().Flush(); err != nil {
		t.Fatal(err)
	}

	// The keys of the clients come behind the million, and the store keeps their tasks.
	clients, end := newBenchClients(db, keyTenant+"-2", keyed), prefixUpper(KeyIdempo(coretask.TenantIdempotencyKey(keyTenant, "~")))
	walk := newKeyWalk(db)
	removed := besideWalk(t, clients, pairs, walk.run, func() bool {
		return !walk.begun.IsZero() && (walk.next == nil || bytes.Compare(walk.next, end) > 0)
	})
	want := gone - removed
	if keyed {
		want += int(clients.created.Load())
	}
	if left := countKeys(t, db); removed == 0 || left != want {
		t.Errorf("%d keys are left, want %d", left, want)
	}
}
