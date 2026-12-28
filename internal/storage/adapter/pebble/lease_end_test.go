package pebble

import (
	"context"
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
