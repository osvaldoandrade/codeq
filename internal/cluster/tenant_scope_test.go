package cluster

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the cluster router to ADR 0018: the tenant of
// the caller travels with every routed call, so the node that owns the data
// applies the same rule as a single node.

const (
	scopeTenantA = "tenant-a"
	scopeTenantB = "tenant-b"
)

func TestRouterAdminQueuesCountsOnlyTheTenantOnEveryNode(t *testing.T) {
	ctx := context.Background()
	router, a, b := newProgressRouter(t)
	enqueue := func(node *testNode, prefix, tenant string) {
		t.Helper()
		id := idOwnedBy(t, router, node, prefix)
		if _, _, err := node.repo.EnqueueWithID(ctx, id, "render", `{}`, 0, "", 3, "", "", time.Time{}, tenant); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	enqueue(a, "local-a", scopeTenantA)
	enqueue(b, "peer-a", scopeTenantA)
	enqueue(b, "peer-a2", scopeTenantA)
	enqueue(a, "local-b", scopeTenantB)
	enqueue(b, "peer-b", scopeTenantB)

	for tenant, want := range map[string]int64{scopeTenantA: 3, scopeTenantB: 2, "tenant-c": 0} {
		got, err := router.AdminQueues(ctx, tenant)
		if err != nil {
			t.Fatalf("AdminQueues(%s): %v", tenant, err)
		}
		label := "codeq:q:render:" + tenant + ":pending:0"
		if n, _ := got[label].(int64); n != want {
			t.Fatalf("%s: %s = %d, want %d (all: %v)", tenant, label, n, want, got)
		}
		if want == 0 && len(got) != 0 || want > 0 && len(got) != 1 {
			t.Fatalf("%s sees %v, want only its own queue", tenant, got)
		}
	}
}

// leasedOn enqueues a task of tenant A owned by node and leases it to
// progressWorker on that node.
func leasedOn(t *testing.T, router *TaskRouter, node *testNode, prefix string) string {
	t.Helper()
	ctx := context.Background()
	id := idOwnedBy(t, router, node, prefix)
	if _, _, err := node.repo.EnqueueWithID(ctx, id, "lease-scope", `{}`, 0, "", 3, "", "", time.Time{}, scopeTenantA); err != nil {
		t.Fatalf("enqueue %s: %v", id, err)
	}
	got, ok, err := node.repo.Claim(ctx, progressWorker, []domain.Command{"lease-scope"}, 60, 50, 3, scopeTenantA)
	if err != nil || !ok || got.ID != id {
		t.Fatalf("claim %s: ok=%v err=%v got=%v", id, ok, err, got)
	}
	return id
}

// routedLeaseCalls runs every lease-holder operation through the router.
func routedLeaseCalls(router *TaskRouter, id, tenant string) map[string]error {
	ctx := context.Background()
	out := map[string]error{
		"heartbeat": router.Heartbeat(ctx, id, progressWorker, tenant, 600),
		"progress":  router.Progress(ctx, id, progressWorker, tenant, json.RawMessage(`{"pct":99}`)),
		"abandon":   router.Abandon(ctx, id, progressWorker, tenant),
	}
	_, _, out["nack"] = router.Nack(ctx, id, progressWorker, tenant, 0, 3, "boom")
	return out
}

// TestRouterLeaseHolderOperationsCarryTheTenant: the owner of a task answers
// the same worker ID of another tenant as it answers an unknown task, whether
// the owner is this node or a peer reached over the cluster RPC.
func TestRouterLeaseHolderOperationsCarryTheTenant(t *testing.T) {
	ctx := context.Background()
	router, a, b := newProgressRouter(t)
	for name, node := range map[string]*testNode{"local": a, "peer": b} {
		id := leasedOn(t, router, node, "lease-"+name)
		before, err := node.repo.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for op, err := range routedLeaseCalls(router, id, scopeTenantB) {
			if err == nil || err.Error() != "not-found" {
				t.Fatalf("%s task, %s as another tenant: %v, want not-found", name, op, err)
			}
		}
		after, err := node.repo.Get(ctx, id)
		if err != nil || after.Status != before.Status || after.WorkerID != before.WorkerID || after.LeaseUntil != before.LeaseUntil ||
			after.Attempts != before.Attempts || string(after.Progress) != string(before.Progress) {
			t.Fatalf("%s task changed from %+v to %+v (%v)", name, before, after, err)
		}
		// The holder's own calls reach the owner and succeed.
		if err := router.Heartbeat(ctx, id, progressWorker, scopeTenantA, 600); err != nil {
			t.Fatalf("%s task, holder heartbeat: %v", name, err)
		}
		if err := router.Progress(ctx, id, progressWorker, scopeTenantA, json.RawMessage(`1`)); err != nil {
			t.Fatalf("%s task, holder progress: %v", name, err)
		}
		if _, _, err := router.Nack(ctx, id, progressWorker, scopeTenantA, 0, 3, "retry"); err != nil {
			t.Fatalf("%s task, holder nack: %v", name, err)
		}
	}
}
