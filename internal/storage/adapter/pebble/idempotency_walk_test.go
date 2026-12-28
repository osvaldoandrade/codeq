package pebble

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const keyTenant = "tenant-a"

// keyFixture is a store in the hands of a leader, whose clock the test moves.
type keyFixture struct {
	*worldShard
	t     *testing.T
	clock *atomic.Int64
}

func newKeyFixture(t *testing.T) *keyFixture {
	t.Helper()
	shard, clock := newLedStore(t)
	shard.reaper.keys.rest, shard.reaper.keys.round = 0, 0
	return &keyFixture{worldShard: shard, t: t, clock: clock}
}

func (f *keyFixture) now() time.Time { return time.Unix(0, f.clock.Load()) }

// create creates a task with a stored key and returns its ID.
func (f *keyFixture) create(ctx context.Context, cmd domain.Command, key string) (string, error) {
	task, err := f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 3, key, "", "", time.Time{}, keyTenant)
	if err != nil {
		return "", err
	}
	return task.ID, nil
}

func (f *keyFixture) mustCreate(ctx context.Context, cmd domain.Command, key string) string {
	f.t.Helper()
	id, err := f.create(ctx, cmd, key)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// walk lets the walk look at every key once.
func (f *keyFixture) walk() error {
	_, err := f.reaper.keySweep(context.Background())
	return err
}

func (f *keyFixture) mustWalk() {
	f.t.Helper()
	if err := f.walk(); err != nil {
		f.t.Fatal(err)
	}
}

// names returns the task that the record of a key names, or nothing.
func (f *keyFixture) names(key string) string {
	f.t.Helper()
	id, err := f.db.Get(KeyIdempo(key))
	if err != nil && !errors.Is(err, ErrNotFound) {
		f.t.Fatal(err)
	}
	return string(id)
}

// plant stores records of keys whose tasks are gone.
func plantKeys(t testing.TB, db *DB, count int, key func(i int) string) {
	t.Helper()
	b := db.Raw().NewBatch()
	for i := range count {
		if err := b.Set(KeyIdempo(key(i)), fmt.Appendf(nil, "gone-%d", i), nil); err != nil {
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
}

func countKeys(t testing.TB, db *DB) int {
	t.Helper()
	it, err := db.Iter([]byte(pIdempo), prefixUpper([]byte(pIdempo)))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for valid := it.First(); valid; valid = it.Next() {
		n++
	}
	return n
}

// TestAKeyLivesAsLongAsItsTask: while the task is stored a create with its key gives
// it back, finished or not. After that the record of the key goes, and a create makes
// a new task. So it is with every form a key was ever stored in, on the shard of
// each.
func TestAKeyLivesAsLongAsItsTask(t *testing.T) {
	const cmd = domain.Command("third") // nobody set a topic for it, so a finished task is kept for a day
	concurrency := domain.WithConcurrency(context.Background(), "customer-1", 0)
	for name, tc := range map[string]struct {
		ctx context.Context
		// stored is the key the create had, and now the one of a create of today.
		stored, now string
	}{
		"a key of a tenant":          {context.Background(), coretask.TenantIdempotencyKey(keyTenant, "order-1"), coretask.TenantIdempotencyKey(keyTenant, "order-1")},
		"a key of an event type":     {context.Background(), coretask.BindingIdempotencyKey(keyTenant, "paid", "order-1"), coretask.BindingIdempotencyKey(keyTenant, "paid", "order-1")},
		"a key from before v0.5.16":  {context.Background(), "order-1", coretask.TenantIdempotencyKey(keyTenant, "order-1")},
		"a key of a concurrency key": {concurrency, coretask.TenantIdempotencyKey(keyTenant, "order-1"), coretask.TenantIdempotencyKey(keyTenant, "order-1")},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaitingWorld(t, 3, true, 0)
			ctx := context.Background()
			create := func(key string) string {
				t.Helper()
				task, err := w.tasks.Enqueue(tc.ctx, cmd, `{}`, 0, "", 3, key, "", "", time.Time{}, keyTenant)
				if err != nil {
					t.Fatal(err)
				}
				return task.ID
			}
			sweep := func() {
				t.Helper()
				for _, shard := range w.shards {
					if _, err := shard.reaper.retentionSweep(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := shard.reaper.keySweep(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			keys := func() (n int) {
				for _, shard := range w.shards {
					n += countKeys(t, shard.db)
				}
				return n
			}
			for i := range w.results.shards {
				w.results.shards[i].clock = w.now
			}

			first := create(tc.stored)
			if _, _, err := w.tasks.Claim(ctx, countWorker, []domain.Command{cmd}, 60, 50, 3, keyTenant); err != nil {
				t.Fatal(err)
			}
			if _, err := w.results.Finish(ctx, submissionBy(countWorker, keyTenant, first, domain.StatusCompleted)); err != nil {
				t.Fatal(err)
			}
			for _, age := range []time.Duration{0, 23 * time.Hour} {
				w.clock.Add(int64(age))
				if sweep(); keys() != 1 || create(tc.now) != first {
					t.Fatalf("%s after its end the key does not give its task back", age)
				}
			}
			w.clock.Add(int64(2 * time.Hour))
			if sweep(); keys() != 0 {
				t.Fatalf("%d keys are left of a task that is gone", keys())
			}
			second := create(tc.now)
			if sweep(); second == first || create(tc.now) != second {
				t.Fatalf("the key made %s again, and now gives back %s", first, create(tc.now))
			}
		})
	}
}

// TestAKeyInUseAgainWhileItIsForgotten: a client uses a key again at the moment its
// record goes. Whoever comes first, in the end one task has the key.
func TestAKeyInUseAgainWhileItIsForgotten(t *testing.T) {
	ctx, key := context.Background(), coretask.TenantIdempotencyKey(keyTenant, "order-1")
	const cmd = domain.Command("first")
	for name, removal := range map[string]struct {
		// free ends the first task of the key, which has a deadline in an hour, and
		// remove is what removes the record then.
		free   func(f *keyFixture, id string) error
		remove func(f *keyFixture) error
	}{
		"the walk finds it": {
			free:   func(f *keyFixture, id string) error { return f.repo.DeleteTask(ctx, id) },
			remove: (*keyFixture).walk,
		},
		"its task is past its deadline": {
			free:   func(f *keyFixture, _ string) error { f.clock.Add(int64(time.Hour)); return nil },
			remove: (*keyFixture).retire,
		},
		"its task had a deadline and was deleted": {
			free:   func(f *keyFixture, id string) error { return f.repo.DeleteTask(ctx, id) },
			remove: (*keyFixture).retire,
		},
	} {
		t.Run(name, func(t *testing.T) {
			arrange := func(t *testing.T) (f *keyFixture, first string) {
				t.Helper()
				f = newKeyFixture(t)
				first = f.mustCreate(domain.WithTaskExpiry(ctx, f.now().Add(time.Hour)), absoluteTestTopic, key)
				if err := removal.free(f, first); err != nil {
					t.Fatal(err)
				}
				return f, first
			}
			// second is what the create of the client gave it.
			check := func(t *testing.T, f *keyFixture, first, second string) {
				t.Helper()
				if second == "" || second == first {
					t.Fatalf("the create gave %q, and the key was that of %s before", second, first)
				}
				f.mustWalk()
				if got := f.names(key); got != second {
					t.Fatalf("the key is that of %q, and the client got %s", got, second)
				}
				if again := f.mustCreate(ctx, cmd, key); again != second {
					t.Fatalf("another create made %s, and did not give %s back", again, second)
				}
			}
			t.Run("while the removal is on its way", func(t *testing.T) {
				f, first := arrange(t)
				var second string
				err, createErr := interleave(f.db, func() error { return removal.remove(f) }, func() (err error) {
					second, err = f.create(ctx, cmd, key)
					return err
				})
				if err != nil || createErr != nil {
					t.Fatalf("remove %v, create %v", err, createErr)
				}
				check(t, f, first, second)
			})
			t.Run("before the removal, and it is on its way", func(t *testing.T) {
				f, first := arrange(t)
				var second string
				createErr, err := interleave(f.db, func() (err error) {
					second, err = f.create(ctx, cmd, key)
					return err
				}, func() error { return removal.remove(f) })
				if err != nil || createErr != nil {
					t.Fatalf("remove %v, create %v", err, createErr)
				}
				check(t, f, first, second)
			})
		})
	}
	t.Run("after the walk has looked", func(t *testing.T) {
		f := newKeyFixture(t)
		first := f.mustCreate(ctx, cmd, key)
		if err := f.repo.DeleteTask(ctx, first); err != nil {
			t.Fatal(err)
		}
		spent, _, err := f.db.spentKeys([]byte(pIdempo), f.now())
		if err != nil || len(spent) != 1 {
			t.Fatalf("the walk found %d keys to remove, %v", len(spent), err)
		}
		second := f.mustCreate(ctx, cmd, key)
		if n, err := f.db.forgetKeys(f.db.leadershipEpoch(), spent); err != nil || n != 0 {
			t.Fatalf("removed %d keys, %v", n, err)
		}
		if got := f.names(key); got != second {
			t.Fatalf("the key is that of %q, want %s", got, second)
		}
	})
}

// retire runs the sweep of the deadlines.
func (f *keyFixture) retire() error {
	_, err := f.db.sweepAbsolute(context.Background(), 10)
	return err
}

// TestOneTaskOfAKeyWhateverTheWalkDoes: many clients use a few keys at once, delete
// the tasks and use the keys again, while the walk goes over them without a rest.
// The clients that use a key at the same time always get the same task.
func TestOneTaskOfAKeyWhateverTheWalkDoes(t *testing.T) {
	ctx := context.Background()
	f := newKeyFixture(t)
	stop := make(chan struct{})
	var walks, clients sync.WaitGroup
	for range 2 {
		walk := newKeyWalk(f.db)
		walk.rest, walk.round = 0, 0
		walks.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := walk.run(ctx, f.now()); err != nil {
					t.Errorf("walk: %v", err)
					return
				}
			}
		})
	}
	for client := range 8 {
		key := coretask.TenantIdempotencyKey(keyTenant, fmt.Sprintf("order-%d", client))
		clients.Go(func() {
			for round := range 150 {
				var got [3]string
				var err [3]error
				var creates sync.WaitGroup
				for i := range got {
					creates.Go(func() { got[i], err[i] = f.create(ctx, "first", key) })
				}
				creates.Wait()
				if e := errors.Join(err[:]...); e != nil {
					t.Errorf("create: %v", e)
					return
				}
				again, e := f.create(ctx, "first", key)
				if e != nil || got[0] != got[1] || got[1] != got[2] || again != got[0] {
					t.Errorf("round %d: one key made the tasks %v and then %s, %v", round, got, again, e)
					return
				}
				if e := f.repo.DeleteTask(ctx, again); e != nil {
					t.Errorf("delete: %v", e)
					return
				}
			}
		})
	}
	clients.Wait()
	close(stop)
	walks.Wait()
	if f.mustWalk(); countKeys(t, f.db) != 0 {
		t.Errorf("%d keys are left, and every task is gone", countKeys(t, f.db))
	}
}

// TestOnlyTheCurrentLeaderForgetsKeys: a node that lost the leadership after it
// looked at a key, and has it again, does not remove the record. Another leader may
// have written it since, and the node may not have applied that yet.
func TestOnlyTheCurrentLeaderForgetsKeys(t *testing.T) {
	f := newKeyFixture(t)
	plantKeys(t, f.db, 1, func(int) string { return "old" })
	epoch, err := f.db.currentLeadership(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	spent, _, err := f.db.spentKeys([]byte(pIdempo), f.now())
	if err != nil || len(spent) != 1 {
		t.Fatalf("the walk found %d keys to remove, %v", len(spent), err)
	}
	f.leader.epoch.Add(1)
	if n, err := f.db.forgetKeys(epoch, spent); n != 0 || !isNotLeader(err) {
		t.Fatalf("removed %d keys, %v", n, err)
	}
	if f.names("old") == "" {
		t.Fatal("the record is gone")
	}

	f.leader.follower.Store(true)
	if f.mustWalk(); f.names("old") == "" {
		t.Fatal("a follower removed the record")
	}
	f.leader.follower.Store(false)
	if f.mustWalk(); f.names("old") != "" {
		t.Fatal("the leader leaves the record")
	}
}

// TestAFailedWalkGoesOnFromThere: what could not be removed is looked at again.
func TestAFailedWalkGoesOnFromThere(t *testing.T) {
	f := newKeyFixture(t)
	plantKeys(t, f.db, 1, func(int) string { return "old" })
	refused := domain.ErrLeaderUnavailable.Withf("the queue of the log is full")
	f.leader.before = func() error { return refused }
	if err := f.walk(); !errors.Is(err, refused) {
		t.Fatalf("the walk ended with %v", err)
	}
	f.reaper.keys.round = time.Hour // so there is no other round
	if f.mustWalk(); f.names("old") != "" {
		t.Fatal("the walk went on behind the record")
	}
}

// commitSizes notes how large every commit of a store is that this node leads.
type commitSizes struct {
	*worldLeader
	sizes []int
}

func (c *commitSizes) Replicate(repr []byte) error {
	c.sizes = append(c.sizes, len(repr))
	return c.worldLeader.Replicate(repr)
}

// TestTheWalkGoesInSteps: no commit of it is large, however many keys there are to
// remove and however long they are.
func TestTheWalkGoesInSteps(t *testing.T) {
	for name, tc := range map[string]struct{ keys, length, commits int }{
		"many keys": {2*keyScan + 1, 0, 3},
		"long keys": {20, 100 << 10, 7}, // three of them reach keyScanBytes
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			sizes := &commitSizes{worldLeader: f.leader}
			f.db.AttachReplicator(sizes)
			plantKeys(t, f.db, tc.keys, func(i int) string { return fmt.Sprintf("%08d", i) + strings.Repeat("k", tc.length) })
			if f.mustWalk(); countKeys(t, f.db) != 0 {
				t.Fatalf("%d keys are left", countKeys(t, f.db))
			}
			if len(sizes.sizes) != tc.commits {
				t.Errorf("%d commits, want %d", len(sizes.sizes), tc.commits)
			}
			for _, size := range sizes.sizes {
				if size > 2*keyScanBytes {
					t.Errorf("a commit has %d bytes", size)
				}
			}
		})
	}
}

// TestTheWalkRests: a tick ends when its time is up and the next one goes on, a
// round has to wait for its turn, and a server that shuts down does not wait for the
// walk.
func TestTheWalkRests(t *testing.T) {
	f := newKeyFixture(t)
	walk := f.reaper.keys
	plant := func() { plantKeys(t, f.db, 2*keyScan, func(i int) string { return fmt.Sprintf("%08d", i) }) }
	tick := func(ctx context.Context, want int) {
		t.Helper()
		if _, err := f.reaper.keySweep(ctx); err != nil {
			t.Fatal(err)
		}
		if got := countKeys(t, f.db); got != want {
			t.Fatalf("%d keys are left, want %d", got, want)
		}
	}
	plant()
	walk.budget, walk.round = 0, keyRound
	tick(t.Context(), keyScan)
	tick(t.Context(), 0)
	plant()
	tick(t.Context(), 2*keyScan) // the round is over
	f.clock.Add(int64(keyRound))
	tick(t.Context(), keyScan)

	// The rest behind the first step would never end.
	plant()
	f.clock.Add(int64(keyRound))
	walk.next, walk.rest, walk.budget = nil, 1<<40, time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	f.leader.after = cancel
	tick(ctx, keyScan)
}

// TestTheReaperForgetsKeys: the walk is one of the loops of a server.
func TestTheReaperForgetsKeys(t *testing.T) {
	f := newKeyFixture(t)
	plantKeys(t, f.db, 1, func(int) string { return "old" })
	ctx, cancel := context.WithCancel(context.Background())
	loops := NewReaper(f.db, time.UTC, slog.New(slog.DiscardHandler), ReaperOptions{LeaseInterval: time.Hour, TTLInterval: time.Millisecond}).Start(ctx)
	defer func() { cancel(); loops() }()
	wait.Until(t, wait.DefaultTimeout, "the reaper to remove the key", func() bool { return f.names("old") == "" })
}

// ---------- the slots of schedules ----------

// storeSchedule stores a schedule of the test that goes on with next.
func (f *keyFixture) storeSchedule(name string, next time.Time) string {
	f.t.Helper()
	id := schedule.PhysicalID(keyTenant, name)
	if err := NewScheduleStore(f.db).write(schedule.Schedule{ScheduleID: id, TenantID: keyTenant, Name: name, Version: 1, NextRunAt: next}, f.db.Set); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// TestTheKeyOfASlotStaysUntilTheSlotIsOver: that takes two days at least, and as long
// as the schedule waits for the slot. Until then the key goes on to say that the slot
// has had its task, and afterwards the slot itself is refused. A slot has one task,
// whatever is left of it.
func TestTheKeyOfASlotStaysUntilTheSlotIsOver(t *testing.T) {
	once := coretask.WithSingleUseKey(context.Background())
	const cmd = domain.Command("first")
	for name, tc := range map[string]struct {
		age   time.Duration
		moves func(f *keyFixture, slot time.Time)
		stays bool
	}{
		"the schedule has gone on, and the slot is new": {
			schedule.SlotKeyKept - time.Minute, func(f *keyFixture, slot time.Time) { f.storeSchedule("nightly", slot.Add(time.Hour)) }, true,
		},
		"the schedule has gone on": {
			schedule.SlotKeyKept, func(f *keyFixture, slot time.Time) { f.storeSchedule("nightly", slot.Add(time.Hour)) }, false,
		},
		"the schedule still waits for the slot": {
			90 * dayLong, func(*keyFixture, time.Time) {}, true,
		},
		"the schedule still waits for the slot, which has a part of a second": {
			90 * dayLong, func(f *keyFixture, slot time.Time) { f.storeSchedule("nightly", slot.Add(time.Second-1)) }, true,
		},
		"the schedule waits for an earlier slot": {
			90 * dayLong, func(f *keyFixture, slot time.Time) { f.storeSchedule("nightly", slot.Add(-time.Hour)) }, true,
		},
		"the schedule is paused": {
			schedule.SlotKeyKept, func(f *keyFixture, _ time.Time) { f.storeSchedule("nightly", time.Time{}) }, false,
		},
		"the schedule was deleted, and the slot is new": {
			schedule.SlotKeyKept - time.Minute, func(f *keyFixture, _ time.Time) { f.dropSchedule("nightly") }, true,
		},
		"the schedule was deleted": {
			schedule.SlotKeyKept, func(f *keyFixture, _ time.Time) { f.dropSchedule("nightly") }, false,
		},
		"nobody can read the schedule": {
			90 * dayLong, func(f *keyFixture, _ time.Time) {
				if err := f.db.Set(scheduleKey(schedule.PhysicalID(keyTenant, "nightly")), []byte("{")); err != nil {
					f.t.Fatal(err)
				}
			}, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			slot := f.now().Truncate(time.Second)
			key := schedule.SlotKey(f.storeSchedule("nightly", slot), slot)
			f.storeSchedule("other", slot.Add(365*dayLong))
			first := f.mustCreate(once, cmd, key)
			f.clock.Store(slot.Add(tc.age).UnixNano())
			tc.moves(f, slot)
			if f.mustWalk(); f.names(key) != first {
				t.Fatal("the key is gone before its task")
			}
			if err := f.repo.DeleteTask(context.Background(), first); err != nil {
				t.Fatal(err)
			}
			if f.mustWalk(); (f.names(key) == first) != tc.stays {
				t.Fatalf("the key names %q, and it stays: %v", f.names(key), tc.stays)
			}
			again, err := f.create(once, cmd, key)
			var spent *coretask.SpentKeyError
			if !errors.As(err, &spent) || tc.stays && spent.TaskID != first {
				t.Fatalf("the slot made another task %s, %v", again, err)
			}
		})
	}
}

func (f *keyFixture) dropSchedule(name string) {
	f.t.Helper()
	if err := f.db.Delete(scheduleKey(schedule.PhysicalID(keyTenant, name))); err != nil {
		f.t.Fatal(err)
	}
}

// TestTheKeysOfManySlots: the walk asks for a schedule once and tells the slots of
// several apart.
func TestTheKeysOfManySlots(t *testing.T) {
	f := newKeyFixture(t)
	start := f.now().Truncate(time.Second).Add(-10 * dayLong)
	const slots = 20
	waits := f.storeSchedule("waits", start.Add(12*time.Hour)) // for its thirteenth slot
	goneOn := f.storeSchedule("went-on", start.Add(30*dayLong))
	for _, id := range []string{waits, goneOn, schedule.PhysicalID(keyTenant, "deleted")} {
		plantKeys(t, f.db, slots, func(i int) string { return schedule.SlotKey(id, start.Add(time.Duration(i)*time.Hour)) })
	}
	f.mustWalk()
	left := map[string]int{}
	for key := range storeContents(t, f.db) {
		if stored, ok := strings.CutPrefix(key, pIdempo); ok {
			id, _, _ := schedule.SlotOf(stored)
			left[id]++
		}
	}
	if len(left) != 1 || left[waits] != slots-12 {
		t.Fatalf("keys that are left by schedule: %v, want %d of %s", left, slots-12, waits)
	}
}
