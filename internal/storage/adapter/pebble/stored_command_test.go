package pebble

import (
	"context"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestTasksUnderAnOldCommandNameSurviveARestart: a create refuses a command
// outside domain.ValidCommand, and the tasks stored under one before that
// rule stay readable and claimable, through the restart an upgrade needs too.
func TestTasksUnderAnOldCommandNameSurviveARestart(t *testing.T) {
	ctx := context.Background()
	commands := []domain.Command{"reports/daily", "reports/daily/eu", "with space", "-leading", "ação", "a/tenant-b"}
	db := openTestDB(t)
	before := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	want := map[string]string{}
	for _, cmd := range commands {
		if domain.ValidCommand(cmd) {
			t.Fatalf("%q is a valid command; this test is about the others", cmd)
		}
		for _, tenant := range []string{scopeTenantA, ""} {
			ready, err := before.Enqueue(ctx, cmd, `{"n":1}`, 0, "", 3, "", "", "", time.Time{}, tenant)
			if err != nil {
				t.Fatal(err)
			}
			later, err := before.Enqueue(ctx, cmd, `{"n":2}`, 0, "", 3, "", "", "", time.Now().Add(time.Hour), tenant)
			if err != nil {
				t.Fatal(err)
			}
			want[ready.ID], want[later.ID] = string(cmd)+" of "+tenant, string(cmd)+" of "+tenant
		}
	}

	after := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	after.clock = func() time.Time { return time.Now().Add(2 * time.Hour) } // the delayed ones are due
	for _, cmd := range commands {
		for _, tenant := range []string{scopeTenantA, ""} {
			stats, err := after.QueueStats(ctx, cmd, tenant)
			if err != nil || stats.Ready != 1 || stats.Delayed != 1 {
				t.Fatalf("%q of %q: stats %+v, %v; want one ready and one delayed", cmd, tenant, stats, err)
			}
			for range 2 {
				task, ok, err := after.Claim(ctx, scopeWorker, []domain.Command{cmd}, 60, 50, 3, tenant)
				if err != nil || !ok {
					t.Fatalf("%q of %q: claim ok=%v err=%v; want both tasks", cmd, tenant, ok, err)
				}
				if got := want[task.ID]; got != string(cmd)+" of "+tenant {
					t.Fatalf("a claim of %q of %q got a task of %q", cmd, tenant, got)
				}
				delete(want, task.ID)
				if read, err := after.Get(ctx, task.ID); err != nil || read.Command != cmd {
					t.Fatalf("read %s: %+v, %v", task.ID, read, err)
				}
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("tasks never claimed: %v", want)
	}
}
