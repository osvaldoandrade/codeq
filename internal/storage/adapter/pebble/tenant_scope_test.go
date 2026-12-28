package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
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

// queueCounts reads AdminQueues for tenant as plain counts, and holds ListQueues to
// them.
func queueCounts(t *testing.T, repo repository.TaskRepository, tenant string) map[string]int64 {
	t.Helper()
	raw, err := repo.AdminQueues(context.Background(), tenant)
	if err != nil {
		t.Fatalf("AdminQueues(%q): %v", tenant, err)
	}
	return sameCounts(t, repo, raw, domain.QueueQuery{TenantID: tenant})
}

// sameCounts returns the counts of an old listing, after it has compared them with
// what ListQueues answers to query, page by page.
func sameCounts(t *testing.T, repo repository.TaskRepository, raw map[string]any, query domain.QueueQuery) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, len(raw))
	for label, v := range raw {
		n, ok := v.(int64)
		if !ok {
			t.Fatalf("count of %s is %T, want int64", label, v)
		}
		out[label] = n
	}
	query.Limit = 1 + len(out)/8
	listed := map[string]int64{}
	for _, q := range listedQueues(t, repo, query) {
		tenant := query.TenantID
		if query.AllTenants {
			tenant = q.TenantID
		} else if q.TenantID != "" {
			t.Errorf("the list of one tenant names the tenant %q", q.TenantID)
		}
		label := "codeq:q:" + string(q.Command)
		if tenant != "" {
			label += ":" + tenant
		}
		add := func(state string, n int64) {
			if n > 0 {
				listed[label+":"+state] += n
			}
		}
		for _, p := range q.ReadyByPriority {
			add("pending:"+strconv.Itoa(p.Priority), p.Count)
		}
		add("delayed", q.Delayed)
		add("inprog", q.InProgress)
		add("dlq", q.DLQ)
		if q.Paused {
			add("paused", 1)
		}
	}
	if !maps.Equal(listed, out) {
		t.Errorf("the list of the queues has the counts %v, want %v", listed, out)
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
	if returned, err := repo.Nack(ctx, dead.ID, scopeWorker, scopeTenantA, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 1}); err != nil || !returned.DeadLettered {
		t.Fatalf("nack to the dead-letter queue: dlq=%v err=%v", returned.DeadLettered, err)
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

// finishTask creates a task of tenant with a client-chosen id, leases it and
// stores a result with the given final status.
func finishTask(t *testing.T, tasks *TaskRepository, results *ResultRepository, id, tenant string, status domain.TaskStatus) {
	t.Helper()
	ctx := context.Background()
	cmd := domain.Command("cleanup-" + id)
	if _, err := tasks.Enqueue(ctx, cmd, `{}`, 0, "", 3, "", "", id, time.Time{}, tenant); err != nil {
		t.Fatalf("enqueue %s: %v", id, err)
	}
	if got, ok, err := tasks.Claim(ctx, scopeWorker, []domain.Command{cmd}, 60, 50, 3, tenant); err != nil || !ok || got.ID != id {
		t.Fatalf("claim %s: %+v ok=%v err=%v", id, got, ok, err)
	}
	finishAs(t, results, scopeWorker, tenant, id, status)
}

// retentionEntries returns the retention index keys that point at id.
func retentionEntries(t *testing.T, db *DB, id string) []string {
	t.Helper()
	lower, upper := PrefixTTL()
	it, err := db.Iter(lower, upper)
	if err != nil {
		t.Fatalf("iterate retention index: %v", err)
	}
	defer it.Close()
	var keys []string
	for valid := it.First(); valid; valid = it.Next() {
		if got, ok := retentionEntryID(it.Key()); ok && got == id {
			keys = append(keys, string(it.Key()))
		}
	}
	return keys
}

func stored(t *testing.T, db *DB, key []byte) bool {
	t.Helper()
	yes, err := db.Has(key)
	if err != nil {
		t.Fatalf("has %q: %v", key, err)
	}
	return yes
}

// allDue is a cutoff after every retention entry the tests write. The
// repository takes any cutoff; the scheduler is what refuses a future one.
func allDue() time.Time { return time.Now().Add(taskRetention + time.Hour) }

func TestCleanupFinishedRemovesOnlyTheTenantsFinishedTasks(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tasks := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	results := NewResultRepository(db, time.UTC)

	finishTask(t, tasks, results, "a-done", scopeTenantA, domain.StatusCompleted)
	finishTask(t, tasks, results, "a-failed", scopeTenantA, domain.StatusFailed)
	finishTask(t, tasks, results, "b-done", scopeTenantB, domain.StatusCompleted)
	finishTask(t, tasks, results, "legacy-done", "", domain.StatusCompleted)
	if _, err := tasks.Enqueue(ctx, "cleanup-waiting", `{}`, 0, "", 3, "", "", "a-waiting", time.Time{}, scopeTenantA); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Enqueue(ctx, "cleanup-running", `{}`, 0, "", 3, "", "", "a-running", time.Time{}, scopeTenantA); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tasks.Claim(ctx, scopeWorker, []domain.Command{"cleanup-running"}, 60, 50, 3, scopeTenantA); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	kept := map[string][]string{}
	for _, id := range []string{"b-done", "legacy-done", "a-waiting", "a-running"} {
		kept[id] = retentionEntries(t, db, id)
		if len(kept[id]) == 0 {
			t.Fatalf("%s has no retention entry before the cleanup", id)
		}
	}

	removed, err := tasks.CleanupFinished(ctx, scopeTenantA, 100, allDue())
	if err != nil || removed != 2 {
		t.Fatalf("CleanupFinished(tenant A) = %d, %v; want 2", removed, err)
	}
	for _, id := range []string{"a-done", "a-failed"} {
		if stored(t, db, KeyTask(id)) || stored(t, db, KeyResult(id)) {
			t.Fatalf("%s kept its body or its result", id)
		}
	}
	for id, before := range kept {
		if !stored(t, db, KeyTask(id)) {
			t.Fatalf("%s lost its body to a cleanup of tenant A", id)
		}
		after := retentionEntries(t, db, id)
		if strings.Join(after, "|") != strings.Join(before, "|") {
			t.Fatalf("%s: retention entries changed from %d to %d", id, len(before), len(after))
		}
	}
	for _, id := range []string{"b-done", "legacy-done"} {
		if !stored(t, db, KeyResult(id)) {
			t.Fatalf("%s lost its result to a cleanup of tenant A", id)
		}
	}
	// A second call finds nothing; tenant B's own cleanup still works.
	if again, err := tasks.CleanupFinished(ctx, scopeTenantA, 100, allDue()); err != nil || again != 0 {
		t.Fatalf("second cleanup of tenant A = %d, %v; want 0", again, err)
	}
	if n, err := tasks.CleanupFinished(ctx, scopeTenantB, 100, allDue()); err != nil || n != 1 || stored(t, db, KeyTask("b-done")) {
		t.Fatalf("cleanup of tenant B = %d, %v; want its one finished task removed", n, err)
	}
}

func TestCleanupFinishedHonorsTheCutoff(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tasks := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	results := NewResultRepository(db, time.UTC)
	finishTask(t, tasks, results, "a-done", scopeTenantA, domain.StatusCompleted)

	// Retention entries are written a day ahead: nothing is due now.
	for _, before := range []time.Time{time.Now(), time.Now().Add(-time.Hour), {}} {
		if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 100, before); err != nil || n != 0 {
			t.Fatalf("cutoff %s removed %d, %v; want nothing", before, n, err)
		}
	}
	if !stored(t, db, KeyTask("a-done")) || !stored(t, db, KeyResult("a-done")) {
		t.Fatal("a task inside its retention was removed")
	}
}

func TestCleanupFinishedStopsAtTheLimitAndSpansCommits(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tasks := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	results := NewResultRepository(db, time.UTC)
	const total = cleanupChunk + 44
	for i := range total {
		finishTask(t, tasks, results, "a-"+strconv.Itoa(i), scopeTenantA, domain.StatusCompleted)
		if i%50 == 0 {
			finishTask(t, tasks, results, "b-"+strconv.Itoa(i), scopeTenantB, domain.StatusCompleted)
		}
	}
	commits := 0
	db.onWrite = func() { commits++ }

	if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 10, allDue()); err != nil || n != 10 {
		t.Fatalf("limit 10 removed %d, %v", n, err)
	}
	if commits != 1 {
		t.Fatalf("limit 10 took %d commits, want 1", commits)
	}
	commits = 0
	if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 0, allDue()); err != nil || n != 100 {
		t.Fatalf("default limit removed %d, %v; want 100", n, err)
	}
	commits = 0
	rest := total - 110
	if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 10*total, allDue()); err != nil || n != rest {
		t.Fatalf("large limit removed %d, %v; want the remaining %d", n, err, rest)
	}
	if want := (rest + cleanupChunk - 1) / cleanupChunk; commits != want {
		t.Fatalf("%d tasks took %d commits, want %d of at most %d tasks", rest, commits, want, cleanupChunk)
	}
	db.onWrite = nil
	for i := 0; i < total; i += 50 {
		if id := "b-" + strconv.Itoa(i); !stored(t, db, KeyTask(id)) {
			t.Fatalf("%s was removed by cleanups of tenant A", id)
		}
	}
}

// TestCleanupFinishedLeavesAbsoluteDeadlinesAlone: a task with an absolute
// deadline retires through its own accounting, never through a tenant's
// cleanup, even once it is dead-lettered.
func TestCleanupFinishedLeavesAbsoluteDeadlinesAlone(t *testing.T) {
	ctx := context.Background()
	db, tasks, _, clock := absoluteFixture(t)
	task := enqueueAbsolute(t, tasks, clock, "abs-failed", "", time.Time{}, 1)
	if _, ok, err := tasks.Claim(ctx, scopeWorker, []domain.Command{absoluteTestTopic}, 60, 50, 1, scopeTenantA); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if returned, err := tasks.Nack(ctx, task.ID, scopeWorker, scopeTenantA, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 1}); err != nil || !returned.DeadLettered {
		t.Fatalf("nack: dlq=%v err=%v", returned.DeadLettered, err)
	}
	if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 100, allDue()); err != nil || n != 0 {
		t.Fatalf("cleanup removed %d, %v; want the absolute task left alone", n, err)
	}
	if !stored(t, db, KeyTask(task.ID)) || len(retentionEntries(t, db, task.ID)) == 0 {
		t.Fatal("a task with an absolute deadline lost its body or its retention entry")
	}
}

func TestCleanupFinishedTakesATaskIndexedTwiceOnce(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tasks := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	results := NewResultRepository(db, time.UTC)
	finishTask(t, tasks, results, "a-done", scopeTenantA, domain.StatusCompleted)
	// A second entry under another due time, as a write that straddles a
	// second boundary leaves behind. The writes of finishTask may have
	// straddled one themselves, so the entries are counted, not assumed.
	extra := KeyTTLIndex(unixSeconds(time.Now().Add(taskRetention+30*time.Minute)), "a-done")
	if err := db.Set(extra, nil); err != nil {
		t.Fatal(err)
	}
	indexed := len(retentionEntries(t, db, "a-done"))
	if indexed < 2 {
		t.Fatalf("the task has %d retention entries, want at least its own and the second one", indexed)
	}
	if n, err := tasks.CleanupFinished(ctx, scopeTenantA, 100, allDue()); err != nil || n != 1 {
		t.Fatalf("cleanup = %d, %v; want the task counted once", n, err)
	}
	if stored(t, db, KeyTask("a-done")) {
		t.Fatal("body kept")
	}
	// The cleanup removed the entry it took the task through. The others
	// have no body left; the reaper's sweep drops them.
	if left := retentionEntries(t, db, "a-done"); len(left) != indexed-1 {
		t.Fatalf("%d of %d entries left, want one fewer: the rest belong to the reaper", len(left), indexed)
	}
	if _, err := tasks.CleanupExpired(ctx, 100, allDue()); err != nil {
		t.Fatal(err)
	}
	if left := retentionEntries(t, db, "a-done"); len(left) != 0 {
		t.Fatalf("the reaper's sweep left %d entries", len(left))
	}
}

func TestShardedCleanupFinishedIsTenantScopedAcrossShards(t *testing.T) {
	ctx := context.Background()
	shards := make([]*TaskRepository, 3)
	resultShards := make([]*ResultRepository, 3)
	dbs := make([]*DB, 3)
	for i := range shards {
		dbs[i] = openTestDB(t)
		shards[i] = NewTaskRepository(dbs[i], time.UTC, "fixed", 1, 5)
		resultShards[i] = NewResultRepository(dbs[i], time.UTC)
	}
	repo := mustShardedTasks(shards)
	finish := func(id, tenant string) {
		t.Helper()
		shard := repo.shardOf(id)
		finishTask(t, shards[shard], resultShards[shard], id, tenant, domain.StatusCompleted)
	}
	const perTenant = 12
	for i := range perTenant {
		finish("a-"+strconv.Itoa(i), scopeTenantA)
		finish("b-"+strconv.Itoa(i), scopeTenantB)
	}
	if n, err := repo.CleanupFinished(ctx, scopeTenantA, 5, allDue()); err != nil || n != 5 {
		t.Fatalf("limit 5 removed %d, %v", n, err)
	}
	if n, err := repo.CleanupFinished(ctx, scopeTenantA, 0, allDue()); err != nil || n != perTenant-5 {
		t.Fatalf("rest removed %d, %v; want %d", n, err, perTenant-5)
	}
	for i := range perTenant {
		id := "b-" + strconv.Itoa(i)
		if !stored(t, dbs[repo.shardOf(id)], KeyTask(id)) {
			t.Fatalf("%s was removed by cleanups of tenant A", id)
		}
	}
}

// leaseHolderCalls runs every lease-holder operation of repo for taskID as
// worker of tenant and returns the error of each, by name. Nack and Defer run
// last: they end a lease they are allowed to touch.
func leaseHolderCalls(repo repository.TaskRepository, taskID, worker, tenant string) map[string]error {
	ctx := context.Background()
	out := map[string]error{}
	_, out["heartbeat"] = repo.Heartbeat(ctx, taskID, worker, tenant, 600)
	_, out["progress"] = repo.Progress(ctx, taskID, worker, tenant, json.RawMessage(`{"pct":99}`))
	_, out["defer"] = repo.Defer(ctx, taskID, worker, tenant, coretask.Deferral{}, coretask.Limits{MaxAttempts: 3})
	_, out["nack"] = repo.Nack(ctx, taskID, worker, tenant, coretask.Nack{Reason: "boom"}, coretask.Limits{MaxAttempts: 3})
	return out
}

// leasedTask enqueues a task of tenant and leases it to scopeWorker.
func leasedTask(t *testing.T, repo repository.TaskRepository, cmd domain.Command, tenant string) *domain.Task {
	t.Helper()
	ctx := context.Background()
	if _, err := repo.Enqueue(ctx, cmd, `{"secret":true}`, 0, "", 3, "", "", "", time.Time{}, tenant); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	task, ok, err := repo.Claim(ctx, scopeWorker, []domain.Command{cmd}, 60, 50, 3, tenant)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	return task
}

func taskJSON(t *testing.T, repo repository.TaskRepository, id string) string {
	t.Helper()
	task, err := repo.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	b, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// assertLeaseNeedsTenant holds a repository to ADR 0018 rule 2: the holder of
// a lease is a worker inside a tenant. The same worker ID in another tenant,
// and an empty worker ID with another tenant, get the answer of an unknown
// task and change nothing.
func assertLeaseNeedsTenant(t *testing.T, repo repository.TaskRepository) {
	t.Helper()
	task := leasedTask(t, repo, "lease-scope", scopeTenantA)
	before := taskJSON(t, repo, task.ID)

	unknown := leaseHolderCalls(repo, "no-such-task", scopeWorker, scopeTenantB)
	for _, caller := range []struct{ name, worker, tenant string }{
		{"the same worker ID in another tenant", scopeWorker, scopeTenantB},
		{"an empty worker ID with another tenant", "", scopeTenantB},
		{"the same worker ID without a tenant", scopeWorker, ""},
		{"a tenant that differs in case", scopeWorker, "Tenant-A"},
	} {
		for op, err := range leaseHolderCalls(repo, task.ID, caller.worker, caller.tenant) {
			if !errors.Is(err, domain.ErrTaskNotFound) || err.Error() != unknown[op].Error() {
				t.Fatalf("%s by %s: %v; want the answer of an unknown task (%v)", op, caller.name, err, unknown[op])
			}
		}
		if after := taskJSON(t, repo, task.ID); after != before {
			t.Fatalf("task changed by %s:\n before %s\n after  %s", caller.name, before, after)
		}
	}

	// Inside the tenant a missing worker ID holds nothing either.
	for op, err := range leaseHolderCalls(repo, task.ID, "", scopeTenantA) {
		if !errors.Is(err, domain.ErrNotLeaseOwner) {
			t.Fatalf("%s without a worker ID: %v, want ErrNotLeaseOwner", op, err)
		}
	}

	// The holder itself keeps every operation.
	ctx := context.Background()
	if _, err := repo.Heartbeat(ctx, task.ID, scopeWorker, scopeTenantA, 600); err != nil {
		t.Fatalf("holder heartbeat: %v", err)
	}
	if _, err := repo.Progress(ctx, task.ID, scopeWorker, scopeTenantA, json.RawMessage(`{"pct":10}`)); err != nil {
		t.Fatalf("holder progress: %v", err)
	}
	if _, err := repo.Progress(ctx, task.ID, "someone-else", scopeTenantA, json.RawMessage(`1`)); !errors.Is(err, domain.ErrNotLeaseOwner) {
		t.Fatalf("another worker of the tenant: %v, want ErrNotLeaseOwner", err)
	}
	if _, err := repo.Nack(ctx, task.ID, scopeWorker, scopeTenantA, coretask.Nack{Reason: "retry"}, coretask.Limits{MaxAttempts: 3}); err != nil {
		t.Fatalf("holder nack: %v", err)
	}
	again := leasedTask(t, repo, "lease-scope-2", scopeTenantA)
	if _, err := repo.Defer(ctx, again.ID, scopeWorker, scopeTenantA, coretask.Deferral{}, coretask.Limits{MaxAttempts: 3}); err != nil {
		t.Fatalf("holder defer: %v", err)
	}
}

func TestLeaseHolderOperationsNeedTheTasksTenant(t *testing.T) {
	assertLeaseNeedsTenant(t, NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5))
}

func TestShardedLeaseHolderOperationsNeedTheTasksTenant(t *testing.T) {
	shards := make([]*TaskRepository, 3)
	for i := range shards {
		shards[i] = NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	}
	assertLeaseNeedsTenant(t, mustShardedTasks(shards))
}

// TestHeartbeatOfAnotherTenantLeavesTheLeaseTable: the in-memory lease is
// extended only for its holder, a worker inside a tenant.
func TestHeartbeatOfAnotherTenantLeavesTheLeaseTable(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	task := leasedTask(t, repo, "lease-table", scopeTenantA)
	held, ok := db.Leases.Get(task.ID)
	if !ok || held.tenantID != scopeTenantA || held.workerID != scopeWorker {
		t.Fatalf("lease entry %+v ok=%v", held, ok)
	}
	if _, err := repo.Heartbeat(context.Background(), task.ID, scopeWorker, scopeTenantB, 3600); err == nil {
		t.Fatal("a heartbeat for another tenant was accepted")
	}
	if db.Leases.Extend(task.ID, scopeWorker, scopeTenantB, held.untilU+3600) {
		t.Fatal("the lease table extended a lease for the same worker ID of another tenant")
	}
	if after, _ := db.Leases.Get(task.ID); after != held {
		t.Fatalf("lease entry changed from %+v to %+v", held, after)
	}
	if !db.Leases.Extend(task.ID, scopeWorker, scopeTenantA, held.untilU+3600) {
		t.Fatal("the holder could not extend its lease")
	}
}

// TestLeaseRepairStillRequeuesAnExpiredLease: the claim path repairs an
// expired lease without knowing its worker, naming the task's tenant.
func TestLeaseRepairStillRequeuesAnExpiredLease(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.reconcile.interval = 0
	task := leasedTask(t, repo, "lease-repair", scopeTenantA)
	expireLeaseOf(t, db, task.ID)

	before := taskJSON(t, repo, task.ID)

	// A claim of another tenant repairs only its own queues.
	if _, ok, err := repo.Claim(ctx, "worker-b", []domain.Command{"lease-repair"}, 60, 50, 3, scopeTenantB); err != nil || ok {
		t.Fatalf("claim of tenant B: ok=%v err=%v", ok, err)
	}
	if after := taskJSON(t, repo, task.ID); after != before {
		t.Fatalf("a claim of tenant B changed the task:\n before %s\n after  %s", before, after)
	}
	if _, _, err := repo.Claim(ctx, "worker-2", []domain.Command{"lease-repair"}, 60, 50, 3, scopeTenantA); err != nil {
		t.Fatalf("claim of tenant A: %v", err)
	}
	got, err := repo.Get(ctx, task.ID)
	if err != nil || got.Status != domain.StatusPending || got.WorkerID != "" || got.Attempts != task.Attempts {
		t.Fatalf("after the repair the task is %+v, %v; want it requeued with the attempts of its claim", got, err)
	}
}

// TestExpiredTaskOfAnotherTenantIsStillNotFound: the tenant is compared
// before the deadline, so an expired task of another tenant does not answer
// differently from an unknown one.
func TestExpiredTaskOfAnotherTenantIsStillNotFound(t *testing.T) {
	_, repo, _, clock := absoluteFixture(t)
	task := enqueueAbsolute(t, repo, clock, "abs-leased", "", time.Time{}, 3)
	if _, ok, err := repo.Claim(context.Background(), scopeWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, scopeTenantA); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	clock.Store(task.ExpiresAt.Add(time.Second).UnixNano())

	for op, err := range leaseHolderCalls(repo, task.ID, scopeWorker, scopeTenantB) {
		if !errors.Is(err, domain.ErrTaskNotFound) {
			t.Fatalf("%s of an expired task of another tenant: %v, want ErrTaskNotFound", op, err)
		}
	}
	for op, err := range leaseHolderCalls(repo, task.ID, scopeWorker, scopeTenantA) {
		if !errors.Is(err, domain.ErrTaskExpired) {
			t.Fatalf("%s of the tenant's own expired task: %v, want ErrTaskExpired", op, err)
		}
	}
}

// enqueueKeyed creates (or replays) a task of tenant under the stored
// idempotency key.
func enqueueKeyed(t *testing.T, repo repository.TaskRepository, storedKey, tenant string) *domain.Task {
	t.Helper()
	task, err := repo.Enqueue(context.Background(), "keyed", `{"tenant":"`+tenant+`"}`, 0, "", 3, storedKey, "", "", time.Time{}, tenant)
	if err != nil {
		t.Fatalf("enqueue for %s under %q: %v", tenant, storedKey, err)
	}
	return task
}

func mappedTask(t *testing.T, db *DB, storedKey string) string {
	t.Helper()
	id, err := db.Get(KeyIdempo(storedKey))
	if errors.Is(err, ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatalf("read mapping %q: %v", storedKey, err)
	}
	return string(id)
}

// TestIdempotencyKeysOfTwoTenantsDoNotMeet: with the tenant form, the same
// client key gives each tenant its own task and its own replay.
func TestIdempotencyKeysOfTwoTenantsDoNotMeet(t *testing.T) {
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	const clientKey = "order-42"
	a := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantA, clientKey), scopeTenantA)
	b := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantB, clientKey), scopeTenantB)
	if a.ID == b.ID || a.TenantID != scopeTenantA || b.TenantID != scopeTenantB {
		t.Fatalf("tenant A got %+v, tenant B got %+v; want one task each", a, b)
	}
	if again := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantA, clientKey), scopeTenantA); again.ID != a.ID {
		t.Fatalf("tenant A replay = %s, want %s", again.ID, a.ID)
	}
	if again := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantB, clientKey), scopeTenantB); again.ID != b.ID {
		t.Fatalf("tenant B replay = %s, want %s", again.ID, b.ID)
	}
}

// TestLegacyIdempotencyMappingReplaysOnlyForItsTenant covers the release of
// dual reads: a mapping stored under the client key alone, as releases up to
// v0.5.15 wrote it, still replays for the tenant that owns its task, is a
// miss for every other tenant, and is never written again.
func TestLegacyIdempotencyMappingReplaysOnlyForItsTenant(t *testing.T) {
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	const clientKey = "order-42"
	keyA := coretask.TenantIdempotencyKey(scopeTenantA, clientKey)
	keyB := coretask.TenantIdempotencyKey(scopeTenantB, clientKey)

	// The old build stored the client key itself.
	old := enqueueKeyed(t, repo, clientKey, scopeTenantA)

	// The owner's retry after the upgrade resolves to the task it created,
	// and writes nothing.
	if replay := enqueueKeyed(t, repo, keyA, scopeTenantA); replay.ID != old.ID {
		t.Fatalf("the owner's retry created %s, want a replay of %s", replay.ID, old.ID)
	}
	if got := mappedTask(t, db, keyA); got != "" {
		t.Fatalf("a replay stored the mapping %q -> %s", keyA, got)
	}

	// Another tenant with the same client key does not see the mapping: it
	// gets its own task, stored under its own key.
	mine := enqueueKeyed(t, repo, keyB, scopeTenantB)
	if mine.ID == old.ID || mine.TenantID != scopeTenantB || mine.Payload == old.Payload {
		t.Fatalf("tenant B got %+v; want its own task, not %s", mine, old.ID)
	}
	if replay := enqueueKeyed(t, repo, keyB, scopeTenantB); replay.ID != mine.ID {
		t.Fatalf("tenant B retry created %s, want a replay of %s", replay.ID, mine.ID)
	}
	if got := mappedTask(t, db, keyB); got != mine.ID {
		t.Fatalf("tenant B mapping -> %q, want %s", got, mine.ID)
	}
	// The old mapping is untouched and still serves its owner.
	if got := mappedTask(t, db, clientKey); got != old.ID {
		t.Fatalf("the old mapping -> %q, want %s", got, old.ID)
	}
	if replay := enqueueKeyed(t, repo, keyA, scopeTenantA); replay.ID != old.ID {
		t.Fatalf("the owner's retry after tenant B's create = %s, want %s", replay.ID, old.ID)
	}
}

// TestLegacyIdempotencyMappingOfADeletedTaskIsAMiss: the retry recreates the
// task and stores it under the tenant form.
func TestLegacyIdempotencyMappingOfADeletedTaskIsAMiss(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	const clientKey = "order-42"
	key := coretask.TenantIdempotencyKey(scopeTenantA, clientKey)
	old := enqueueKeyed(t, repo, clientKey, scopeTenantA)
	if err := repo.DeleteTask(ctx, old.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	fresh := enqueueKeyed(t, repo, key, scopeTenantA)
	if fresh.ID == old.ID || mappedTask(t, db, key) != fresh.ID {
		t.Fatalf("retry after delete = %s (mapping -> %q); want a new task stored under the tenant form", fresh.ID, mappedTask(t, db, key))
	}
}

// TestOnlyTheTenantFormReadsALegacyMapping: a binding key, a schedule key and
// a key of another shape never fall back to the client key alone.
func TestOnlyTheTenantFormReadsALegacyMapping(t *testing.T) {
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	const clientKey = "order-42"
	old := enqueueKeyed(t, repo, clientKey, scopeTenantA)
	for name, stored := range map[string]string{
		"binding form":  coretask.BindingIdempotencyKey(scopeTenantA, "keyed", clientKey),
		"schedule form": schedule.SlotKey(scopeTenantA+".nightly", time.Unix(0, 0)),
		"other prefix":  "tenant-a-2\x00" + clientKey,
	} {
		if got := enqueueKeyed(t, repo, stored, scopeTenantA); got.ID == old.ID {
			t.Fatalf("%s %q replayed the task stored under the client key", name, stored)
		}
	}
}

// TestShardedLegacyIdempotencyMappingIsFoundOnItsOwnShard: the client key
// alone and the tenant form hash to different shards; the retry still finds
// the task the old build created, and another tenant still does not.
func TestShardedLegacyIdempotencyMappingIsFoundOnItsOwnShard(t *testing.T) {
	// Three shards: with a power of two, the shard of a key depends only on
	// the low bits of the hash, which a common suffix keeps equal.
	shards := make([]*TaskRepository, 3)
	for i := range shards {
		shards[i] = NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	}
	repo := mustShardedTasks(shards)
	clientKey := ""
	for i := 0; clientKey == "" && i < 1000; i++ {
		candidate := "order-" + strconv.Itoa(i)
		if repo.shardOf(candidate) != repo.shardOf(coretask.TenantIdempotencyKey(scopeTenantA, candidate)) {
			clientKey = candidate
		}
	}
	if clientKey == "" {
		t.Fatal("no client key whose two forms hash to different shards")
	}
	old := enqueueKeyed(t, repo, clientKey, scopeTenantA)
	if replay := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantA, clientKey), scopeTenantA); replay.ID != old.ID {
		t.Fatalf("the owner's retry created %s, want a replay of %s", replay.ID, old.ID)
	}
	mine := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantB, clientKey), scopeTenantB)
	if mine.ID == old.ID || mine.TenantID != scopeTenantB {
		t.Fatalf("tenant B got %+v; want its own task", mine)
	}
	if replay := enqueueKeyed(t, repo, coretask.TenantIdempotencyKey(scopeTenantB, clientKey), scopeTenantB); replay.ID != mine.ID {
		t.Fatalf("tenant B retry created %s, want a replay of %s", replay.ID, mine.ID)
	}
}
