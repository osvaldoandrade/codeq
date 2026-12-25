package pebble

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the storage adapter to ADR 0018: an operation
// made for one tenant reads and changes only that tenant's entries.

const (
	scopeTenantA = "tenant-a"
	scopeTenantB = "tenant-b"
	scopeWorker  = "worker-1"
)

// queueCounts reads AdminQueues for tenant as plain counts.
func queueCounts(t *testing.T, repo repository.TaskRepository, tenant string) map[string]int64 {
	t.Helper()
	raw, err := repo.AdminQueues(context.Background(), tenant)
	if err != nil {
		t.Fatalf("AdminQueues(%q): %v", tenant, err)
	}
	out := make(map[string]int64, len(raw))
	for label, v := range raw {
		n, ok := v.(int64)
		if !ok {
			t.Fatalf("count of %s is %T, want int64", label, v)
		}
		out[label] = n
	}
	return out
}

// seedTenantQueues gives tenant A ready, delayed, in-progress and
// dead-lettered entries and tenant B one ready entry of a command they share
// and one of its own. Each claimed command holds one task, so the outcome
// does not depend on the order in which shards are visited.
func seedTenantQueues(t *testing.T, repo repository.TaskRepository) {
	t.Helper()
	ctx := context.Background()
	enqueue := func(cmd domain.Command, tenant string, priority int, visibleAt time.Time) {
		t.Helper()
		if _, err := repo.Enqueue(ctx, cmd, `{}`, priority, "", 1, "", "", "", visibleAt, tenant); err != nil {
			t.Fatalf("enqueue %s for %s: %v", cmd, tenant, err)
		}
	}
	enqueue("render", scopeTenantA, 0, time.Time{})
	enqueue("render", scopeTenantA, 0, time.Time{})
	enqueue("render", scopeTenantA, 7, time.Time{})
	enqueue("render", scopeTenantA, 0, time.Now().Add(time.Hour))
	enqueue("encode", scopeTenantA, 0, time.Time{})
	enqueue("export", scopeTenantA, 0, time.Time{})
	enqueue("render", scopeTenantB, 0, time.Time{})
	enqueue("billing", scopeTenantB, 3, time.Time{})

	// A's export task is dead-lettered (maxAttempts 1) and its encode task
	// stays in progress.
	dead, ok, err := repo.Claim(ctx, scopeWorker, []domain.Command{"export"}, 60, 50, 1, scopeTenantA)
	if err != nil || !ok {
		t.Fatalf("claim export: ok=%v err=%v", ok, err)
	}
	if _, dlq, err := repo.Nack(ctx, dead.ID, scopeWorker, 0, 1, "boom"); err != nil || !dlq {
		t.Fatalf("nack to the dead-letter queue: dlq=%v err=%v", dlq, err)
	}
	if _, ok, err := repo.Claim(ctx, scopeWorker, []domain.Command{"encode"}, 60, 50, 1, scopeTenantA); err != nil || !ok {
		t.Fatalf("claim encode: ok=%v err=%v", ok, err)
	}
}

func assertQueueCountsAreTenantScoped(t *testing.T, repo repository.TaskRepository) {
	t.Helper()
	seedTenantQueues(t, repo)

	wantA := map[string]int64{
		"codeq:q:render:tenant-a:pending:0": 2,
		"codeq:q:render:tenant-a:pending:7": 1,
		"codeq:q:render:tenant-a:delayed":   1,
		"codeq:q:encode:tenant-a:inprog":    1,
		"codeq:q:export:tenant-a:dlq":       1,
	}
	wantB := map[string]int64{
		"codeq:q:render:tenant-b:pending:0":  1,
		"codeq:q:billing:tenant-b:pending:3": 1,
	}
	for tenant, want := range map[string]map[string]int64{scopeTenantA: wantA, scopeTenantB: wantB} {
		got := queueCounts(t, repo, tenant)
		if len(got) != len(want) {
			t.Fatalf("%s: counts %v, want %v", tenant, got, want)
		}
		for label, n := range want {
			if got[label] != n {
				t.Fatalf("%s: %s = %d, want %d (all: %v)", tenant, label, got[label], n, got)
			}
		}
	}
	// A tenant without queues, and the tenant-less legacy bucket, see nothing.
	for _, tenant := range []string{"tenant-c", "", "tenant", "tenant-a-2"} {
		if got := queueCounts(t, repo, tenant); len(got) != 0 {
			t.Fatalf("tenant %q sees %v, want nothing", tenant, got)
		}
	}
}

func TestAdminQueuesCountsOnlyTheTenant(t *testing.T) {
	assertQueueCountsAreTenantScoped(t, NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5))
}

func TestShardedAdminQueuesCountsOnlyTheTenant(t *testing.T) {
	shards := make([]*TaskRepository, 3)
	for i := range shards {
		shards[i] = NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	}
	assertQueueCountsAreTenantScoped(t, mustShardedTasks(shards))
}

// TestAdminQueuesSkipsCommandsOfOtherTenants walks a keyspace where the
// tenant's commands sit between commands only other tenants use, including
// names that share a prefix with the tenant's own.
func TestAdminQueuesSkipsCommandsOfOtherTenants(t *testing.T) {
	ctx := context.Background()
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	for _, q := range []struct{ cmd, tenant string }{
		{"a", scopeTenantB},
		{"render", scopeTenantA},
		{"render-fast", scopeTenantB},
		{"render.v2", scopeTenantA},
		{"rendez", scopeTenantB},
		{"zz", scopeTenantB},
		{"legacy", ""},
	} {
		if _, err := repo.Enqueue(ctx, domain.Command(q.cmd), `{}`, 0, "", 1, "", "", "", time.Time{}, q.tenant); err != nil {
			t.Fatalf("enqueue %s: %v", q.cmd, err)
		}
	}
	got := queueCounts(t, repo, scopeTenantA)
	if len(got) != 2 || got["codeq:q:render:tenant-a:pending:0"] != 1 || got["codeq:q:render.v2:tenant-a:pending:0"] != 1 {
		t.Fatalf("tenant A sees %v, want its two commands", got)
	}
	for label := range queueCounts(t, repo, scopeTenantB) {
		if !strings.Contains(label, ":"+scopeTenantB+":") {
			t.Fatalf("tenant B sees %s", label)
		}
	}
	if legacy := queueCounts(t, repo, ""); len(legacy) != 1 || legacy["codeq:q:legacy:pending:0"] != 1 {
		t.Fatalf("tenant-less bucket sees %v, want only its own entry", legacy)
	}
}
