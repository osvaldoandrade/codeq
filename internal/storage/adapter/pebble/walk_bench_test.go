//go:build bench

package pebble

import (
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

// This file holds what the benchmarks of the walks share. Clients create a task, claim
// one and complete it as fast as they can, on a store that syncs every commit. They do so
// in turns, and in every second turn a walk of the reaper runs beside them.

const (
	benchTurn   = 2 * time.Second
	benchQueues = 4
)

func openBenchDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(Options{Path: t.TempDir(), FsyncOnCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	keepFinished(db)
	enforcePolicies(db)
	return db
}

// besideWalk lets the clients take their turns, in pairs, and prints what they saw. run is
// one tick of the walk, and over reports whether nothing is left for it. The result is how
// many records the walk has removed.
func besideWalk(t *testing.T, clients *benchClients, pairs int, run func(ctx context.Context, now time.Time) (sweepResult, error), over func() bool) int {
	t.Helper()
	removed, walked := 0, time.Duration(0)
	walking := func() benchFigures {
		ctx, cancel := context.WithTimeout(t.Context(), benchTurn)
		defer cancel()
		var loop sync.WaitGroup
		loop.Go(func() {
			for ctx.Err() == nil && !over() {
				began := time.Now()
				res, err := run(ctx, began)
				if err != nil {
					t.Errorf("walk: %v", err)
					return
				}
				removed, walked = removed+res.done, walked+time.Since(began)
			}
		})
		defer loop.Wait()
		return clients.work(t, benchTurn)
	}
	clients.work(t, benchTurn) // fills the caches
	var alone, beside benchFigures
	for pair := 0; pair < pairs && !over(); pair++ {
		var without, with benchFigures
		// Every second pair begins with the walk, so a trend counts for both.
		if pair%2 == 0 {
			without = clients.work(t, benchTurn)
			with = walking()
		} else {
			with = walking()
			without = clients.work(t, benchTurn)
		}
		t.Logf("pair %2d  alone %s", pair, without)
		t.Logf("pair %2d  walk  %s", pair, with)
		alone.add(without)
		beside.add(with)
	}
	t.Logf("in all   alone %s", alone)
	t.Logf("in all   walk  %s", beside)
	t.Logf("%d removed in %s, %.0f a second", removed, walked.Round(time.Millisecond), float64(removed)/walked.Seconds())
	return removed
}

// benchFigures is what clients saw in some turns.
type benchFigures struct {
	rates           []float64 // cycles a second, by turn
	creates, claims []time.Duration
}

func (f *benchFigures) add(more benchFigures) {
	f.rates = append(f.rates, more.rates...)
	f.creates = append(f.creates, more.creates...)
	f.claims = append(f.claims, more.claims...)
}

func (f benchFigures) String() string {
	slices.Sort(f.rates)
	slices.Sort(f.creates)
	slices.Sort(f.claims)
	at := func(took []time.Duration, percent int) time.Duration {
		return took[len(took)*percent/100].Round(10 * time.Microsecond)
	}
	return fmt.Sprintf("%6.0f cycles/s (%.0f to %.0f)   create p50 %8s p99 %8s   claim p50 %8s p99 %8s",
		f.rates[len(f.rates)/2], f.rates[0], f.rates[len(f.rates)-1], at(f.creates, 50), at(f.creates, 99), at(f.claims, 50), at(f.claims, 99))
}

// benchCommand spreads the clients, and what is planted for a walk, over a few queues.
func benchCommand(i int) domain.Command {
	return domain.Command(fmt.Sprintf("bench-%d", i%benchQueues))
}

// benchClients create, claim and complete tasks in the queues of a tenant.
type benchClients struct {
	repo            *TaskRepository
	results         *ResultRepository
	tenant, payload string
	keyed           bool // whether every create brings an idempotency key
	created         atomic.Int64
}

func newBenchClients(db *DB, tenant string, keyed bool) *benchClients {
	return &benchClients{
		repo:    NewTaskRepository(db, time.UTC, "fixed", 1, 5),
		results: NewResultRepository(db, time.UTC),
		tenant:  tenant, payload: fmt.Sprintf(`{"text":%q}`, strings.Repeat("x", 200)), keyed: keyed,
	}
}

func (c *benchClients) create(ctx context.Context, cmd domain.Command) error {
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
func (c *benchClients) work(t *testing.T, d time.Duration) benchFigures {
	t.Helper()
	const clients = 64
	var (
		mu   sync.Mutex
		all  sync.WaitGroup
		seen benchFigures
	)
	began := time.Now()
	for client := range clients {
		all.Go(func() {
			ctx, cmd, worker := context.Background(), benchCommand(client), fmt.Sprintf("worker-%d", client)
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
