//go:build bench

package pebble

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestBacklogBench measures how fast workers claim and complete the tasks of a long backlog,
// and how often a task has to be read from a file for that (#986). Two stores have the same
// backlog. In the first the tasks have IDs of the server, which begin with the time. In the
// second a client has made up random IDs, so tasks that are claimed one after the other lie
// far apart.
//
//	go test -tags=bench -v -run='^TestBacklogBench$' ./internal/storage/adapter/pebble
//
// The stores take turns, and only one is open at a time: each turn begins with an empty
// cache. What is not in the cache comes from the disk, or from the page cache on a machine
// with much memory. So look at the reads as well as at the tasks a second.
func TestBacklogBench(t *testing.T) {
	const backlog, rounds = 2_000_000, 20
	stores := []*backlogStore{{name: "in order", newID: coretask.NewID}, {name: "random", newID: uuid.NewString}}
	for _, s := range stores {
		s.path = t.TempDir()
		s.open(t, func() { s.plant(t, backlog) })
	}
	for round := range rounds {
		for i := range stores {
			s := stores[(round+i)%2]
			s.open(t, func() { s.rates = append(s.rates, s.consume(t, benchTurn)) })
		}
	}
	for _, s := range stores {
		slices.Sort(s.rates)
		slices.Sort(s.claims)
		at := func(percent int) time.Duration {
			return s.claims[len(s.claims)*percent/100].Round(10 * time.Microsecond)
		}
		t.Logf("%-8s  %6.0f tasks/s (%.0f to %.0f)   %.2f reads a task   claim p50 %8s p99 %8s",
			s.name, s.rates[rounds/2], s.rates[0], s.rates[rounds-1], float64(s.reads)/float64(len(s.claims)), at(50), at(99))
	}
}

type backlogStore struct {
	*benchClients
	name   string
	path   string
	newID  func() string
	rates  []float64 // tasks a second, by turn
	claims []time.Duration
	reads  int64 // blocks that were not in the cache
}

// open opens the store with the memory of a small server while do runs.
func (s *backlogStore) open(t *testing.T, do func()) {
	t.Helper()
	db, err := Open(Options{Path: s.path, FsyncOnCommit: true, CacheBytes: 64 << 20, MemTableBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	keepFinished(db)
	enforcePolicies(db)
	s.benchClients = newBenchClients(db, keyTenant, false)
	do()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// plant creates tasks that wait, with payloads that do not compress away.
func (s *backlogStore) plant(t *testing.T, count int) {
	t.Helper()
	creates := make([]coretask.Create, 250)
	for done := 0; done < count; done += len(creates) {
		for i := range creates {
			text := make([]string, 5)
			for j := range text {
				text[j] = uuid.NewString()
			}
			creates[i] = coretask.Create{
				Context: context.Background(), Command: benchCommand(i), TaskID: s.newID(), TenantID: s.tenant,
				Payload: fmt.Sprintf(`{"text":%q}`, strings.Join(text, "")), MaxAttempts: 3,
			}
		}
		for _, created := range s.repo.EnqueueMany(creates) {
			if created.Err != nil {
				t.Fatal(created.Err)
			}
		}
	}
}

// consume lets workers claim and complete tasks for a while, and returns how many a second.
func (s *backlogStore) consume(t *testing.T, d time.Duration) float64 {
	t.Helper()
	const workers = 64
	var (
		mu   sync.Mutex
		all  sync.WaitGroup
		done int
	)
	began, misses := time.Now(), s.repo.db.Raw().Metrics().BlockCache.Misses
	for i := range workers {
		all.Go(func() {
			ctx, worker := context.Background(), fmt.Sprintf("worker-%d", i)
			var claims []time.Duration
			for time.Since(began) < d {
				at := time.Now()
				task, ok, err := s.repo.Claim(ctx, worker, []domain.Command{benchCommand(i)}, 60, 50, 3, s.tenant)
				claims = append(claims, time.Since(at))
				if err != nil || !ok {
					t.Errorf("claim: %v, %v", ok, err)
					return
				}
				if _, err := s.results.Finish(ctx, submissionBy(worker, s.tenant, task.ID, domain.StatusCompleted)); err != nil {
					t.Errorf("finish: %v", err)
					return
				}
			}
			mu.Lock()
			defer mu.Unlock()
			s.claims, done = append(s.claims, claims...), done+len(claims)
		})
	}
	all.Wait()
	s.reads += s.repo.db.Raw().Metrics().BlockCache.Misses - misses
	return float64(done) / time.Since(began).Seconds()
}
