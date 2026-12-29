//go:build bench

package pebble

import (
	"fmt"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestRetentionWalkBench measures what the removal of finished tasks costs the creates and
// the claims beside it, and how many tasks a second go (#946). The store holds a million
// whose time is over.
//
//	go test -c -tags=bench -o pebble.test ./internal/storage/adapter/pebble
//	./pebble.test -test.v -test.run=TestRetentionWalkBench
//
// The walk reads every task that it removes. A machine with much memory has them in its
// page cache, so the disk does not count. On Linux it does with a limit for the memory:
//
//	systemd-run --user --scope -p MemoryMax=600M -p MemorySwapMax=0 ./pebble.test ...
//
// It prints figures, and fails only when the walk did not do its work.
func TestRetentionWalkBench(t *testing.T) {
	const overdue = 1_000_000
	db := openBenchDB(t)
	plantOverdue(t, db, overdue)
	clients := newBenchClients(db, keyTenant+"-2", false)
	walk := newRetentionWalk(db)
	removed := besideWalk(t, clients, 40, walk.run, func() bool { return !walk.begun.IsZero() && len(walk.line) == 0 })
	left := 0
	for i := range benchQueues {
		lower, upper := db.entriesOf(benchCommand(i), keyTenant, queuekey.Finished).bounds()
		it, err := db.Iter(lower, upper)
		if err != nil {
			t.Fatal(err)
		}
		for valid := it.First(); valid; valid = it.Next() {
			left++
		}
		if err := it.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if removed == 0 || left != overdue-removed {
		t.Errorf("%d tasks are left, want %d", left, overdue-removed)
	}
}

// plantOverdue writes tasks that finished more than a day ago. Their IDs are random, as the
// ones that the server gives, so nearly every task is a read of its own.
func plantOverdue(t *testing.T, db *DB, count int) {
	t.Helper()
	payload := fmt.Sprintf(`{"text":%q}`, strings.Repeat("x", 200))
	from := time.Now().Add(-72 * time.Hour)
	b := db.Raw().NewBatch()
	for i := range count {
		at := from.Add(time.Duration(i) * 100 * time.Microsecond)
		task := &domain.Task{ID: uuid.NewString(), Command: benchCommand(i), TenantID: keyTenant, Payload: payload, Status: domain.StatusInProgress, Attempts: 1, CreatedAt: at}
		if _, err := db.stageFinish(b, task, ending{status: domain.StatusCompleted, attempt: coretask.EndAttempt(task, domain.AttemptCompleted, "")}, at); err != nil {
			t.Fatal(err)
		}
		if err := b.Set(KeyResult(task.ID), []byte(`{}`), nil); err != nil {
			t.Fatal(err)
		}
		if b.Len() > 4<<20 || i == count-1 {
			if err := b.Commit(pebbledb.NoSync); err != nil {
				t.Fatal(err)
			}
			b = db.Raw().NewBatch()
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Raw().Flush(); err != nil {
		t.Fatal(err)
	}
	if err := db.Raw().Compact([]byte(pTasks), prefixUpper([]byte(pTasks)), true); err != nil {
		t.Fatal(err)
	}
}
