package pebble

import (
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// allQueueCounts reads AdminQueuesAllTenants as plain counts.
func allQueueCounts(t *testing.T, repo repository.TaskRepository) map[string]int64 {
	t.Helper()
	raw, err := repo.AdminQueuesAllTenants(context.Background())
	if err != nil {
		t.Fatalf("AdminQueuesAllTenants: %v", err)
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

// assertAllTenantsAreCounted: the view across tenants is the views of the
// tenants together, the tenant-less one included.
func assertAllTenantsAreCounted(t *testing.T, repo repository.TaskRepository) {
	t.Helper()
	if got := allQueueCounts(t, repo); len(got) != 0 {
		t.Fatalf("an empty store has queues: %v", got)
	}
	seedTenantQueues(t, repo)
	ctx := context.Background()
	for range 2 {
		if _, err := repo.Enqueue(ctx, "legacy", `{}`, 0, "", 1, "", "", "", time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int64{}
	for _, tenant := range []string{scopeTenantA, scopeTenantB, ""} {
		maps.Copy(want, queueCounts(t, repo, tenant))
	}
	if want["codeq:q:render:tenant-a:pending:0"] != 2 || want["codeq:q:billing:tenant-b:pending:3"] != 1 || want["codeq:q:legacy:pending:0"] != 2 || len(want) != 8 {
		t.Fatalf("the views of the tenants: %v", want)
	}
	if got := allQueueCounts(t, repo); !maps.Equal(got, want) {
		t.Fatalf("across tenants: %v, want %v", got, want)
	}
}

// layouts are a store that is not split and one split into three shards.
func layouts(t *testing.T) map[string]repository.TaskRepository {
	t.Helper()
	shards := make([]*TaskRepository, 3)
	for i := range shards {
		shards[i] = NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	}
	return map[string]repository.TaskRepository{
		"one store":    NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5),
		"three shards": mustShardedTasks(shards),
	}
}

func TestAdminQueuesAllTenants(t *testing.T) {
	for name, repo := range layouts(t) {
		t.Run(name, func(t *testing.T) { assertAllTenantsAreCounted(t, repo) })
	}
}

// TestAdminQueuesAllTenantsStopsWithTheRequest: the walk reads the whole
// store, so it ends when the caller has left, and gives no partial counts.
func TestAdminQueuesAllTenantsStopsWithTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, repo := range layouts(t) {
		seedTenantQueues(t, repo)
		if out, err := repo.AdminQueuesAllTenants(ctx); !errors.Is(err, context.Canceled) || out != nil {
			t.Errorf("%s: got %v, %v; want no counts and context.Canceled", name, out, err)
		}
	}
}

// TestEntryLabelNamesEveryQueue: a label names the command and the tenant the
// key was built from, for every queue. That holds for the commands stored
// before new ones had to pass domain.ValidCommand, for a tenant called like a
// queue, and when the bytes of a sequence number or a score read like a
// separator.
func TestEntryLabelNamesEveryQueue(t *testing.T) {
	commands := []domain.Command{"render", "pending", "reports/daily", "reports/daily/eu", "a/tenant-b", "x/pending/y", "x/inprog", "/", "with space"}
	tenants := []string{scopeTenantA, "", "pending", "inprog", "delayed", "dlq"}
	numbers := []uint64{
		0, 1, 1 << 40, ^uint64(0),
		binary.BigEndian.Uint64([]byte("/inprog/")), binary.BigEndian.Uint64([]byte("\x00\x00\x00/dlq/")), binary.BigEndian.Uint64([]byte("////////")),
	}
	const id = "5f0c1a4e-0000-4000-8000-000000000001"
	check := func(key []byte, want string) {
		t.Helper()
		entry, ok := queuekey.Read(key, func([]byte) ([]byte, error) { return nil, ErrNotFound })
		got := ""
		if ok {
			got = entryLabel(entry)
		}
		if got != want {
			t.Errorf("%q is labeled %q, want %q", key, got, want)
		}
	}
	for _, cmd := range commands {
		for _, tenant := range tenants {
			queue := "codeq:q:" + string(cmd)
			if tenant != "" {
				queue += ":" + tenant
			}
			for _, n := range numbers {
				for _, prio := range []int{0, 5, 9} {
					check(KeyPending(cmd, tenant, prio, n, id), queue+":pending:"+strconv.Itoa(prio))
				}
				check(KeyDelayed(cmd, tenant, n, id), queue+":delayed")
			}
			check(KeyInprog(cmd, tenant, id), queue+":inprog")
			check(KeyDLQ(cmd, tenant, id), queue+":dlq")
		}
	}
	for _, key := range [][]byte{nil, KeyTask(id), []byte(pQueue), []byte(pQueue + "render"), []byte(pQueue + "render/acme/other/" + id), []byte(pQueue + "/pending/"), []byte(pQueue + "render/dlq/" + id)} {
		check(key, "")
	}
}

// TestOldCommandNamesShowAcrossTenants: the queues of a command that new tasks
// may not use any more are still in the view an operator looks for them in.
func TestOldCommandNamesShowAcrossTenants(t *testing.T) {
	ctx := context.Background()
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	for _, tenant := range []string{scopeTenantA, "dlq"} {
		if _, err := repo.Enqueue(ctx, "reports/daily", `{}`, 4, "", 1, "", "", "", time.Time{}, tenant); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int64{"codeq:q:reports/daily:tenant-a:pending:4": 1, "codeq:q:reports/daily:dlq:pending:4": 1}
	if got := allQueueCounts(t, repo); !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
