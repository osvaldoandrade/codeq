package pebble

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestLeaseNeverEndsEarly: a lease covers the time that was asked for, whatever
// fraction of a second it starts at. The task, the lease table and the table a
// new leader builds agree on its end, and the reaper keeps to it.
func TestLeaseNeverEndsEarly(t *testing.T) {
	ctx := context.Background()
	const cmd, asked = domain.Command("lease-end"), 60 * time.Second // what claim and claimMany ask for
	for name, take := range map[string]func(t *testing.T, f *changeFixture) *domain.Task{
		"claim":       func(t *testing.T, f *changeFixture) *domain.Task { t.Helper(); return f.claim(t, cmd) },
		"batch claim": func(t *testing.T, f *changeFixture) *domain.Task { t.Helper(); return f.claimMany(t, cmd) },
		"heartbeat": func(t *testing.T, f *changeFixture) *domain.Task {
			t.Helper()
			task := f.claim(t, cmd)
			extended, err := f.repo.Heartbeat(ctx, task.ID, countWorker, countTenant, int(asked/time.Second))
			stored := f.stored(t, task.ID)
			if err != nil || extended.LeaseUntil != stored.LeaseUntil {
				t.Fatalf("heartbeat: %+v, %v; the task says %s", extended, err, stored.LeaseUntil)
			}
			return stored
		},
	} {
		for _, fraction := range []time.Duration{0, time.Nanosecond, 600 * time.Millisecond, time.Second - time.Nanosecond} {
			f := newChangeFixture(t)
			start := time.Date(2026, 1, 1, 0, 0, 0, int(fraction), time.UTC)
			now := start
			f.repo.clock = func() time.Time { return now }
			f.reaper.now = f.repo.clock
			f.enqueue(t, cmd, 5)
			task := take(t, f)

			end, err := time.Parse(time.RFC3339, task.LeaseUntil)
			if early := start.Add(asked).Sub(end); err != nil || early > 0 || early <= -time.Second {
				t.Fatalf("%s at %s: the lease ends at %s (%v), %s early", name, start.Format(time.RFC3339Nano), task.LeaseUntil, err, early)
			}
			inTable, _ := f.db.Leases.Get(task.ID)
			f.db.Leases.Clear()
			if err := f.repo.recoverLeases(); err != nil {
				t.Fatalf("recover: %v", err)
			}
			if rebuilt, _ := f.db.Leases.Get(task.ID); inTable.untilU != end.Unix() || rebuilt != inTable {
				t.Fatalf("%s: the lease table has %+v, rebuilt %+v; the task says %s", name, inTable, rebuilt, task.LeaseUntil)
			}

			now = end.Add(-time.Nanosecond)
			if moved, err := f.reaper.sweepLeases(ctx); err != nil || moved != 0 {
				t.Fatalf("%s: the sweep moved %d tasks just before the lease ended, %v", name, moved, err)
			}
			now = end
			if moved, err := f.reaper.sweepLeases(ctx); err != nil || moved != 1 {
				t.Fatalf("%s: the sweep moved %d tasks once the lease ended, %v", name, moved, err)
			}
		}
	}
}

// TestWhoHoldsALease: a node that stops waits for the workers that have a task whose
// result it can store. A lease that is over holds nothing, and neither does one of a shard
// that another node leads.
func TestWhoHoldsALease(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	db := &DB{Leases: newLeaseTable()}
	for task, lease := range map[string]struct {
		worker, tenant string
		until          int64
	}{
		"one":     {"w1", "tenant-a", now.Unix() + 60},
		"another": {"w1", "tenant-a", now.Unix()},
		"foreign": {"w1", "tenant-b", now.Unix() + 60},
		"over":    {"w2", "tenant-a", now.Unix() - 1},
	} {
		db.Leases.Set(task, lease.worker, domain.CmdGenerateMaster, lease.tenant, lease.until)
	}
	held := map[LeaseHolder]struct{}{{"w9", "tenant-a"}: {}} // another shard has this one
	db.AddLeaseHolders(now, held)
	want := map[LeaseHolder]struct{}{{"w9", "tenant-a"}: {}, {"w1", "tenant-a"}: {}, {"w1", "tenant-b"}: {}}
	if !maps.Equal(held, want) {
		t.Errorf("%v hold a lease, want %v", held, want)
	}
	db.Leases.setCounting(false)
	clear(held)
	if db.AddLeaseHolders(now, held); len(held) > 0 {
		t.Errorf("%v hold a lease of a shard that this node does not lead", held)
	}
}
