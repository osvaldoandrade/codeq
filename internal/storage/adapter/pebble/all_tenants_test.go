package pebble

import (
	"context"
	"encoding/binary"
	"maps"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// allQueueCounts returns the numbers in the list of the queues of every tenant.
func allQueueCounts(t *testing.T, repo repository.TaskRepository) map[string]int64 {
	t.Helper()
	return listedCounts(t, repo, domain.QueueQuery{AllTenants: true})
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
	if want["render:tenant-a:ready:0"] != 2 || want["billing:tenant-b:ready:3"] != 1 || want["legacy:ready:0"] != 2 || len(want) != 8 {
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

func TestTheQueueListAcrossTenants(t *testing.T) {
	for name, repo := range layouts(t) {
		t.Run(name, func(t *testing.T) { assertAllTenantsAreCounted(t, repo) })
	}
}

// TestEveryQueueKeyIsReadBack: a key gives back the command, the tenant, the state
// and the priority that it was built from. That holds for a command and a tenant
// called like a queue, and when the bytes of a sequence number or a score read
// like a separator.
func TestEveryQueueKeyIsReadBack(t *testing.T) {
	commands := []domain.Command{"render", "pending", "inprog", "dlq"}
	tenants := []string{scopeTenantA, "", "pending", "inprog", "delayed", "dlq"}
	numbers := []uint64{
		0, 1, 1 << 40, ^uint64(0),
		binary.BigEndian.Uint64([]byte("/inprog/")), binary.BigEndian.Uint64([]byte("\x00\x00\x00/dlq/")), binary.BigEndian.Uint64([]byte("////////")),
	}
	const id = "5f0c1a4e-0000-4000-8000-000000000001"
	type place struct {
		command, tenant string
		state           domain.QueueState
		priority        int
	}
	check := func(key []byte, want place) {
		t.Helper()
		var got place
		if entry, ok := queuekey.Read(key); ok {
			got = place{string(entry.Command), string(entry.Tenant), entry.State, entry.Priority}
		}
		if got != want {
			t.Errorf("%q is read as %+v, want %+v", key, got, want)
		}
	}
	for _, cmd := range commands {
		for _, tenant := range tenants {
			for _, n := range numbers {
				for _, prio := range []int{0, 5, 9} {
					check(KeyPending(cmd, tenant, prio, n, id), place{string(cmd), tenant, domain.QueueStateReady, prio})
				}
				check(KeyDelayed(cmd, tenant, n, id), place{string(cmd), tenant, domain.QueueStateDelayed, 0})
			}
			check(KeyInprog(cmd, tenant, id), place{string(cmd), tenant, domain.QueueStateInProgress, 0})
			check(KeyDLQ(cmd, tenant, id), place{string(cmd), tenant, domain.QueueStateDLQ, 0})
		}
	}
	for _, key := range [][]byte{nil, KeyTask(id), []byte(pQueue), []byte(pQueue + "render"), []byte(pQueue + "render/acme/other/" + id), []byte(pQueue + "/pending/"), []byte(pQueue + "render/dlq/" + id)} {
		check(key, place{})
	}
}
