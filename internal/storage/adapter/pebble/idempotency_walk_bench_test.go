//go:build bench

package pebble

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestKeyWalkBench measures what the walk over the idempotency keys costs the creates
// and the claims beside it (#928). Clients create a task, claim one and complete it as
// fast as they can, on a store that syncs every commit and holds a million keys of
// tasks that are gone. They do so in turns, and in every second turn the walk runs.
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
	const gone, turn = 1_000_000, 2 * time.Second
	db, err := Open(Options{Path: t.TempDir(), FsyncOnCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keepFinished(db)
	enforcePolicies(db)
	plantKeys(t, db, gone, func(int) string { return coretask.TenantIdempotencyKey(keyTenant, uuid.NewString()) })
	if err := db.Raw().Flush(); err != nil {
		t.Fatal(err)
	}

	// The keys of the clients come behind the million, and the store keeps their tasks.
	clients, end := newKeyClients(db, keyTenant+"-2", keyed), prefixUpper(KeyIdempo(coretask.TenantIdempotencyKey(keyTenant, "~")))
	walk := newKeyWalk(db)
	removed, walked := 0, time.Duration(0)
	over := func() bool { return !walk.begun.IsZero() && (walk.next == nil || bytes.Compare(walk.next, end) > 0) }
	walking := func() keyFigures {
		ctx, cancel := context.WithTimeout(t.Context(), turn)
		defer cancel()
		var loop sync.WaitGroup
		loop.Go(func() {
			for ctx.Err() == nil && !over() {
				began := time.Now()
				res, err := walk.run(ctx, began)
				if err != nil {
					t.Errorf("walk: %v", err)
					return
				}
				removed, walked = removed+res.done, walked+time.Since(began)
			}
		})
		defer loop.Wait()
		return clients.work(t, turn)
	}
	clients.work(t, turn) // fills the caches
	var alone, beside keyFigures
	for pair := 0; pair < pairs && !over(); pair++ {
		var without, with keyFigures
		// Every second pair begins with the walk, so a trend counts for both.
		if pair%2 == 0 {
			without = clients.work(t, turn)
			with = walking()
		} else {
			with = walking()
			without = clients.work(t, turn)
		}
		t.Logf("pair %2d  alone %s", pair, without)
		t.Logf("pair %2d  walk  %s", pair, with)
		alone.add(without)
		beside.add(with)
	}
	t.Logf("in all   alone %s", alone)
	t.Logf("in all   walk  %s", beside)
	t.Logf("%d keys removed in %s", removed, walked.Round(time.Millisecond))
	want := gone - removed
	if keyed {
		want += int(clients.created.Load())
	}
	if left := countKeys(t, db); removed == 0 || left != want {
		t.Errorf("%d keys are left, want %d", left, want)
	}
}

// keyFigures is what clients saw in some turns.
type keyFigures struct {
	rates           []float64 // cycles a second, by turn
	creates, claims []time.Duration
}

func (f *keyFigures) add(more keyFigures) {
	f.rates = append(f.rates, more.rates...)
	f.creates = append(f.creates, more.creates...)
	f.claims = append(f.claims, more.claims...)
}

func (f keyFigures) String() string {
	slices.Sort(f.rates)
	slices.Sort(f.creates)
	slices.Sort(f.claims)
	at := func(took []time.Duration, percent int) time.Duration {
		return took[len(took)*percent/100].Round(10 * time.Microsecond)
	}
	return fmt.Sprintf("%6.0f cycles/s (%.0f to %.0f)   create p50 %8s p99 %8s   claim p50 %8s p99 %8s",
		f.rates[len(f.rates)/2], f.rates[0], f.rates[len(f.rates)-1], at(f.creates, 50), at(f.creates, 99), at(f.claims, 50), at(f.claims, 99))
}

// keyClients create, claim and complete tasks in four queues of a tenant.
type keyClients struct {
	repo            *TaskRepository
	results         *ResultRepository
	tenant, payload string
	keyed           bool // whether every create brings an idempotency key
	created         atomic.Int64
}

func newKeyClients(db *DB, tenant string, keyed bool) *keyClients {
	return &keyClients{
		repo:    NewTaskRepository(db, time.UTC, "fixed", 1, 5),
		results: NewResultRepository(db, time.UTC),
		tenant:  tenant, payload: fmt.Sprintf(`{"text":%q}`, strings.Repeat("x", 200)), keyed: keyed,
	}
}

func (c *keyClients) create(ctx context.Context, cmd domain.Command) error {
	key := ""
	if c.keyed {
		key = coretask.TenantIdempotencyKey(c.tenant, uuid.NewString())
	}
	_, err := c.repo.Enqueue(ctx, cmd, c.payload, 0, "", 3, key, "", "", time.Time{}, c.tenant)
	if err == nil {
		c.created.Add(1)
	}
	return err
}

// work lets the clients go through their cycle for a while.
func (c *keyClients) work(t *testing.T, d time.Duration) keyFigures {
	t.Helper()
	const clients = 64
	var (
		mu   sync.Mutex
		all  sync.WaitGroup
		seen keyFigures
	)
	began := time.Now()
	for client := range clients {
		all.Go(func() {
			ctx, cmd, worker := context.Background(), domain.Command(fmt.Sprintf("bench-%d", client%4)), fmt.Sprintf("worker-%d", client)
			var creates, claims []time.Duration
			for time.Since(began) < d {
				at := time.Now()
				if err := c.create(ctx, cmd); err != nil {
					t.Errorf("create: %v", err)
					return
				}
				creates, at = append(creates, time.Since(at)), time.Now()
				task, ok, err := c.repo.Claim(ctx, worker, []domain.Command{cmd}, 60, 50, 3, c.tenant)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				claims = append(claims, time.Since(at))
				if !ok {
					continue
				}
				if _, err := c.results.Finish(ctx, submissionBy(worker, c.tenant, task.ID, domain.StatusCompleted)); err != nil {
					t.Errorf("finish: %v", err)
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			seen.creates, seen.claims = append(seen.creates, creates...), append(seen.claims, claims...)
		})
	}
	all.Wait()
	seen.rates = []float64{float64(len(seen.creates)) / time.Since(began).Seconds()}
	return seen
}
