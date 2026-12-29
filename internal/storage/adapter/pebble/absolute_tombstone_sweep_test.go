package pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// retireOne accepts one absolute task, moves the clock past its deadline and
// sweeps until it is retired, returning the identity body after retirement.
func retireOne(t *testing.T, id string) (*DB, *TaskRepository, func(time.Duration), []byte) {
	t.Helper()
	db, repo, _, clock := absoluteFixture(t)
	enqueueAbsolute(t, repo, clock, id, "", time.Time{}, 3)
	advance := func(d time.Duration) { clock.Add(int64(d)) }
	advance(2 * time.Hour)
	if n, err := db.sweepAbsolute(context.Background(), 512); err != nil || n != 1 {
		t.Fatalf("retire sweep = %d, %v", n, err)
	}
	body, err := db.Get(absoluteKey(id))
	if err != nil {
		t.Fatalf("tombstone missing after retirement: %v", err)
	}
	identity, err := db.readAbsoluteIdentity(id)
	if err != nil || identity == nil || identity.RetiredAt == nil {
		t.Fatalf("identity not retired: %+v %v", identity, err)
	}
	assertNoPayloadIndexes(t, db, id)
	return db, repo, advance, body
}

func TestAbsoluteSweepLeavesSettledTombstoneUnwritten(t *testing.T) {
	const id = "logs-settled"
	db, repo, advance, retired := retireOne(t, id)

	for visit := range 3 {
		before := db.Raw().Metrics().WAL.BytesIn
		if n, err := db.sweepAbsolute(context.Background(), 512); err != nil || n != 0 {
			t.Fatalf("visit %d: sweep = %d, %v", visit, n, err)
		}
		if written := db.Raw().Metrics().WAL.BytesIn - before; written != 0 {
			t.Fatalf("visit %d rewrote a settled tombstone: %d WAL bytes", visit, written)
		}
	}
	body, err := db.Get(absoluteKey(id))
	if err != nil || !bytes.Equal(body, retired) {
		t.Fatalf("tombstone changed: %s, %v", body, err)
	}

	// The replay guarantee is unchanged while the window is open.
	ctx := coretask.WithExpiry(context.Background(), time.Now().Add(time.Hour))
	if _, err = repo.Enqueue(ctx, absoluteTestTopic, `{"batch":"sensitive-payload"}`, 3, "", 3, "", "", id, time.Time{}, dedupeTenant); !errors.Is(err, domain.ErrTaskExpired) {
		t.Fatalf("replay inside window = %v, want ErrTaskExpired", err)
	}
	if count, err := db.absoluteCount(); err != nil || count != 1 {
		t.Fatalf("count inside window = %d, %v", count, err)
	}

	// After the window the same sweep still removes the tombstone.
	advance(absoluteReplayWindow + time.Minute)
	if _, err = db.sweepAbsolute(context.Background(), 512); err != nil {
		t.Fatal(err)
	}
	if yes, err := db.Has(absoluteKey(id)); err != nil || yes {
		t.Fatalf("tombstone survived its window: %v %v", yes, err)
	}
	if count, err := db.absoluteCount(); err != nil || count != 0 {
		t.Fatalf("count after window = %d, %v", count, err)
	}
	if active, err := db.HasAbsoluteTopicCustody(context.Background(), dedupeTenant, absoluteTestTopic); err != nil || active {
		t.Fatalf("custody after window = %v, %v", active, err)
	}
}

func TestAbsoluteSweepStillPurgesRetiredTombstoneWithResidue(t *testing.T) {
	const id = "logs-residue"
	db, _, _, _ := retireOne(t, id)

	// A reverse reference left behind (e.g. restored from an older snapshot)
	// keeps the tombstone eligible for purge, which removes both keys.
	stray := KeyTTLIndex(1, id)
	if err := db.Set(stray, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Set(absoluteRefKey(id, stray), stray); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sweepAbsolute(context.Background(), 512); err != nil {
		t.Fatal(err)
	}
	for _, key := range [][]byte{stray, absoluteRefKey(id, stray)} {
		if yes, err := db.Has(key); err != nil || yes {
			t.Fatalf("residue %q survived: %v %v", key, yes, err)
		}
	}
	if yes, err := db.Has(absoluteKey(id)); err != nil || !yes {
		t.Fatalf("tombstone lost inside its window: %v %v", yes, err)
	}
}

func TestAbsoluteSweepStillPurgesRetiredTombstoneWithRestoredRow(t *testing.T) {
	const id = "logs-restored"
	db, repo, _, _ := retireOne(t, id)

	// A task row reappearing under a retired identity (restore of an older
	// snapshot) is expired by its own deadline and must be removed again.
	row := domain.Task{ID: id, Command: absoluteTestTopic, Payload: `{"batch":"sensitive-payload"}`, TenantID: dedupeTenant, Status: domain.StatusPending, CreatedAt: time.Now().Add(-3 * time.Hour).UTC()}
	deadline := time.Now().Add(-time.Hour).UTC()
	row.ExpiresAt = &deadline
	body, err := json.Marshal(&row)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Set(KeyTask(id), body); err != nil {
		t.Fatal(err)
	}
	if _, err = db.sweepAbsolute(context.Background(), 512); err != nil {
		t.Fatal(err)
	}
	if yes, err := db.Has(KeyTask(id)); err != nil || yes {
		t.Fatalf("restored row survived: %v %v", yes, err)
	}
	if got, err := repo.Get(context.Background(), id); err == nil || got != nil {
		t.Fatalf("restored row visible: %+v %v", got, err)
	}
}

// TestAnIDInUseAgainWhileItsTombstoneLeaves: the ID of a retired task is free once
// the replay window is over, and a client may use it for a task without a deadline
// just when the sweep removes the tombstone. Such a task does not wait for the
// sweep, and the sweep leaves everything of it alone.
func TestAnIDInUseAgainWhileItsTombstoneLeaves(t *testing.T) {
	ctx, queue := context.Background(), domain.Command("first")
	for moment, arm := range map[string]func(leader *worldLeader, use func()){
		"while the sweep commits": func(leader *worldLeader, use func()) {
			leader.before = func() error { use(); return nil }
		},
		"right after its commit": func(leader *worldLeader, use func()) { leader.after = use },
	} {
		t.Run(moment, func(t *testing.T) {
			shard, clock := newLedStore(t)
			results := NewResultRepository(shard.db, time.UTC)
			create := func(ctx context.Context, cmd domain.Command) {
				t.Helper()
				for _, id := range []string{"finished", "held", "waiting"} { // claimed in this order
					if _, err := shard.repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", id, time.Time{}, "tenant-a"); err != nil {
						t.Fatal(err)
					}
				}
			}
			sweep := func(want int) {
				t.Helper()
				if n, err := shard.db.sweepAbsolute(ctx, 10); err != nil || n != want {
					t.Fatalf("the sweep retired %d tasks, %v; want %d", n, err, want)
				}
			}
			create(coretask.WithExpiry(ctx, time.Unix(0, clock.Load()).Add(time.Hour)), absoluteTestTopic)
			clock.Add(int64(time.Hour))
			sweep(3)
			clock.Add(int64(absoluteReplayWindow))
			arm(shard.leader, func() {
				create(ctx, queue)
				if tasks, err := shard.repo.ClaimMany(ctx, countWorker, []domain.Command{queue}, 60, 2, 50, 3, "tenant-a"); err != nil || len(tasks) != 2 {
					t.Fatalf("claimed %d tasks, %v; want 2", len(tasks), err)
				}
				if _, err := results.Finish(ctx, submissionBy(countWorker, "tenant-a", "finished", domain.StatusCompleted)); err != nil {
					t.Fatal(err)
				}
			})
			sweep(0)

			for id, want := range map[string]domain.TaskStatus{
				"finished": domain.StatusCompleted, "held": domain.StatusInProgress, "waiting": domain.StatusPending,
			} {
				if identity, err := shard.db.readAbsoluteIdentity(id); err != nil || identity != nil {
					t.Errorf("%s: the tombstone is %+v, %v; want none", id, identity, err)
				}
				if task, err := shard.repo.Get(ctx, id); err != nil || task.Command != queue || task.Status != want {
					t.Errorf("%s: the new task is %+v, %v; want it %s", id, task, err, want)
				}
			}
			if _, err := results.GetResult(ctx, "finished"); err != nil {
				t.Errorf("the result of the new task: %v", err)
			}
			if lease, held := shard.db.Leases.Get("held"); !held || lease.workerID != countWorker {
				t.Errorf("the lease of the new task is %+v, held: %v", lease, held)
			}
			requireCounted(t, "after the sweep", shard.db.waiting.tasks, shard.db)
		})
	}
}
