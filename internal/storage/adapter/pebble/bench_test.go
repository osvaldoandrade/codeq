package pebble

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// BenchmarkClaimNoDelayed reproduces the bench-shape scenario (lots of
// claims, zero delayed entries). Before the fast-path skip, every Claim
// opened a Pebble iter through moveDueDelayedForTenant for nothing —
// Phase 0 profiling pinned this at ~27% of all heap allocs. With the
// counter check this drops to a single atomic load per Claim.
//
// Run: go test -bench BenchmarkClaimNoDelayed -benchmem ./internal/storage/adapter/pebble/
func BenchmarkClaimNoDelayed(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.reconcile.interval = time.Hour // disable lease-expiry sweep noise
	cmd := domain.Command("GENERATE_MASTER")

	// Pre-fill enough pending tasks to outlast the bench.
	for i := range b.N + 1 {
		if _, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, ""); err != nil {
			b.Fatalf("seed enqueue %d: %v", i, err)
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := range b.N {
		t, _, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil {
			b.Fatalf("claim %d: %v", i, err)
		}
		if t == nil {
			b.Fatalf("claim %d returned no task", i)
		}
	}
}

// BenchmarkFinishMany measures the result-submission hot path that
// /v1/codeq/tasks/batch/results and the worker stream drive: one read per
// task and one commit for the batch.
//
// Run: go test -bench BenchmarkFinishMany -benchmem ./internal/storage/adapter/pebble/
func BenchmarkFinishMany(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()
	taskRepo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	resRepo := NewResultRepository(db, time.UTC)
	cmd := domain.Command("GENERATE_MASTER")

	const batchSize = 10
	taskRepo.reconcile.interval = time.Hour
	// Pre-fill, claim, and stage one batch's worth of inprog tasks per b.N
	// so each iteration only measures the save+complete batch.
	totalTasks := b.N * batchSize
	ids := make([]string, totalTasks)
	for i := range totalTasks {
		t, err := taskRepo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, "")
		if err != nil {
			b.Fatalf("seed enqueue %d: %v", i, err)
		}
		ids[i] = t.ID
		claimed, _, err := taskRepo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil || claimed == nil {
			b.Fatalf("seed claim %d: %v", i, err)
		}
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := range b.N {
		submissions := make([]coretask.Submission, batchSize)
		for j, id := range ids[i*batchSize : (i+1)*batchSize] {
			submissions[j] = coretask.Submission{WorkerID: "w", Result: domain.ResultRecord{TaskID: id, Status: domain.StatusCompleted, Artifacts: []domain.ArtifactOut{}}}
		}
		for _, finished := range resRepo.FinishMany(ctx, submissions) {
			if finished.Err != nil {
				b.Fatalf("finish: %v", finished.Err)
			}
		}
	}
}

// BenchmarkEnqueueParallel_Direct bypasses the coalescer by calling
// pebble.Batch.Commit directly. Use it as the control against
// BenchmarkEnqueueParallel to measure the net throughput swing the
// coalescer delivers (positive on -cpu high, neutral or negative on
// -cpu 1 since the coalescer adds one channel hop).
func BenchmarkEnqueueParallel_Direct(b *testing.B) {
	dir := b.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	b.ResetTimer()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			batch := db.Raw().NewBatch()
			if err := batch.Set([]byte("k"), []byte("v"), nil); err != nil {
				b.Fatalf("set: %v", err)
			}
			if err := batch.Commit(pebbledb.NoSync); err != nil {
				b.Fatalf("commit: %v", err)
			}
			_ = batch.Close()
		}
	})
}

// BenchmarkEnqueueParallel measures the throughput win from group commit
// on the hottest write path: many goroutines calling Enqueue concurrently.
// Pre-coalescer, each Enqueue spent the bulk of its time waiting on the
// Pebble commitPipeline mutex (96% of mutex profile in Phase 0). The
// coalescer collapses N concurrent commits into one, so we'd expect this
// benchmark to scale near-linearly with -cpu up to maxMergeBatch.
//
// Run: go test -bench BenchmarkEnqueueParallel -benchmem -cpu 1,4,16 ./internal/storage/adapter/pebble/
func BenchmarkEnqueueParallel(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	cmd := domain.Command("GENERATE_MASTER")

	b.ResetTimer()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, ""); err != nil {
				b.Fatalf("enqueue: %v", err)
			}
		}
	})
}

// BenchmarkClaimNoDelayed_IterForced is the "as if the fast path didn't
// exist" control: we lie about the counter by bumping it to 1 between
// every Claim, which makes moveDueDelayedForTenant fall through to the
// Pebble iter even though there's nothing to do. Diff against
// BenchmarkClaimNoDelayed shows the raw alloc / wallclock savings the
// fast-path skip delivers.
func BenchmarkClaimNoDelayed_IterForced(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.reconcile.interval = time.Hour
	cmd := domain.Command("GENERATE_MASTER")

	for i := range b.N + 1 {
		if _, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Time{}, ""); err != nil {
			b.Fatalf("seed enqueue %d: %v", i, err)
		}
	}

	// A delayed task that is not due forces the iter open.
	if _, err := repo.Enqueue(ctx, cmd, `{"x":1}`, 5, "", 3, "", "", "", time.Now().Add(24*time.Hour), ""); err != nil {
		b.Fatalf("seed delayed: %v", err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := range b.N {
		t, _, err := repo.Claim(ctx, "w", []domain.Command{cmd}, 60, 50, 3, "")
		if err != nil {
			b.Fatalf("claim %d: %v", i, err)
		}
		if t == nil {
			b.Fatalf("claim %d returned no task", i)
		}
	}
}

// BenchmarkLockTask is what the stripe of a task costs a claim when nobody else
// wants it.
func BenchmarkLockTask(b *testing.B) {
	db, err := Open(Options{Path: b.TempDir()})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()
	ids := make([]string, 1024)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		db.lockTask(ids[i%len(ids)]).Unlock()
	}
}

// BenchmarkPublishLooksForItsCopies measures what a publish with an ID of the
// publisher's pays to learn whether the message was published before (#1005): one
// iterator over the task IDs that begin like its copies, on each shard. The store
// has many other tasks, on disk. For comparison it reads one ID that is not there,
// which is what a create with a 'taskId' does.
//
// Run: go test -run '^$' -bench BenchmarkPublishLooksForItsCopies -benchmem ./internal/storage/adapter/pebble/
func BenchmarkPublishLooksForItsCopies(b *testing.B) {
	for _, tasks := range []int{10_000, 1_000_000} {
		b.Run(fmt.Sprintf("%d tasks", tasks), func(b *testing.B) {
			db, err := Open(Options{Path: b.TempDir()})
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer db.Close()
			repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
			publisher := NewPublisher(nil, repo)
			body, err := sonic.Marshal(&domain.Task{Command: "GENERATE_MASTER", Payload: `{"x":1}`, Status: domain.StatusCompleted, TenantID: "acme"})
			if err != nil {
				b.Fatal(err)
			}
			batch := db.Raw().NewBatch()
			for n := range tasks {
				if err := batch.Set(KeyTask(uuid.NewString()), body, nil); err != nil {
					b.Fatal(err)
				}
				if n%10_000 == 9_999 || n == tasks-1 {
					if err := batch.Commit(pebbledb.NoSync); err != nil {
						b.Fatal(err)
					}
					batch = db.Raw().NewBatch()
				}
			}
			known := fanout.Message{ID: "order-4711", TenantID: "acme", Topic: "events", Payload: `{"x":1}`}
			for n := range 16 {
				sub := queuetopic.Subscription{Name: fmt.Sprintf("consumer-%02d", n), Command: queuetopic.SubscriptionCommand("events", fmt.Sprintf("consumer-%02d", n))}
				copied, err := sonic.Marshal(known.Copy(sub, nil, time.Now()))
				if err != nil {
					b.Fatal(err)
				}
				if err := db.Set(KeyTask(fanout.CopyID(known.ID, sub.Name)), copied); err != nil {
					b.Fatal(err)
				}
			}
			if err := db.Raw().Flush(); err != nil {
				b.Fatal(err)
			}

			b.Run("a message that was never published", func(b *testing.B) {
				b.ReportAllocs()
				for i := range b.N {
					w := &publish{Publisher: publisher, m: fanout.Message{ID: "invoice-" + strconv.Itoa(i), TenantID: "acme", Topic: "events"}, copies: map[string]*domain.Task{}}
					if looked, err := w.search(repo); err != nil || looked != 0 {
						b.Fatalf("looked at %d IDs, %v", looked, err)
					}
				}
			})
			b.Run("a message with 16 copies", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					w := &publish{Publisher: publisher, m: known, copies: map[string]*domain.Task{}}
					if looked, err := w.search(repo); err != nil || looked != 16 || len(w.copies) != 16 {
						b.Fatalf("looked at %d IDs and found %d copies, %v", looked, len(w.copies), err)
					}
				}
			})
			b.Run("one read of an ID that is not there", func(b *testing.B) {
				b.ReportAllocs()
				for i := range b.N {
					if _, err := db.Get(KeyTask("invoice-" + strconv.Itoa(i) + ":consumer-00")); !errors.Is(err, ErrNotFound) {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
