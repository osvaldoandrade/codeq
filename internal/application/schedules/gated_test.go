package schedules

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// The catalog opens while the server runs: the check is asked on every call.
func TestGatedStoreIsClosedUntilTheCatalogIsAvailable(t *testing.T) {
	ctx := context.Background()
	slot := runnerStart.Add(time.Minute)
	inner := &memStore{sc: schedule.Schedule{ScheduleID: "tenant-a.sync", Version: 1, NextRunAt: slot}}
	closed := errors.New("the cluster is at version 0")
	store := NewGatedStore(inner, func() error { return closed })
	// Every method of the store, reduced to its error.
	calls := map[string]func() error{
		"Get":     func() error { _, err := store.Get(ctx, "tenant-a", "sync"); return err },
		"Current": func() error { _, err := store.Current(ctx, "tenant-a", "sync"); return err },
		"List":    func() error { _, err := store.List(ctx, "tenant-a"); return err },
		"ListPage": func() error {
			page, err := store.ListPage(ctx, "tenant-a", 1, "")
			if err == nil && len(page.Schedules) != 1 {
				t.Errorf("ListPage on the open catalog = %+v", page)
			}
			return err
		},
		"Delete": func() error { return store.Delete(ctx, "tenant-a", "sync") },
		"Due":    func() error { _, err := store.Due(ctx, slot); return err },
		"Advance": func() error {
			_, _, err := store.Advance(ctx, "tenant-a.sync", schedule.Step{Version: 1, Slot: slot, TaskID: "task-1", Next: slot.Add(time.Minute)})
			return err
		},
		"RecordRun": func() error { return store.RecordRun(ctx, "tenant-a.sync", schedule.Run{TaskID: "task-2"}) },
		"Upsert":    func() error { _, _, err := store.Upsert(ctx, schedule.Schedule{}); return err },
	}
	for name, call := range calls {
		var unavailable *schedule.UnavailableError
		if err := call(); !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "the cluster is at version 0") {
			t.Errorf("%s on a closed catalog = %v, want an UnavailableError with the reason", name, err)
		}
	}
	if inner.advances != 0 || inner.dueScans != 0 || len(inner.sc.RecentRuns) != 0 {
		t.Fatalf("a closed catalog was used: %d advances, %d scans, %d runs", inner.advances, inner.dueScans, len(inner.sc.RecentRuns))
	}

	closed = nil
	for name, call := range calls {
		// The fake refuses every upsert with an error of its own.
		if err := call(); (err != nil) != (name == "Upsert") {
			t.Errorf("%s on the open catalog = %v", name, err)
		}
	}
	if inner.advances != 1 || inner.dueScans != 1 || len(inner.sc.RecentRuns) != 1 {
		t.Fatalf("the open catalog did not reach the store: %d advances, %d scans, %d runs", inner.advances, inner.dueScans, len(inner.sc.RecentRuns))
	}
}
