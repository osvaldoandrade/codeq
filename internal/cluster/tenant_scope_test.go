package cluster

import (
	"context"
	"testing"
	"time"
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
