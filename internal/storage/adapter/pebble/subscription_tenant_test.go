package pebble

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file hold the subscription repository to ADR 0018: a
// subscription belongs to the tenant of the token that created it, and every
// lookup made for a task sees only the subscriptions of that task's tenant.

// subscribe stores a subscription of tenant for the given event types that
// lasts ttlSeconds, and returns it.
func subscribe(t *testing.T, repo *subscriptionRepo, tenant string, ttlSeconds int, eventTypes ...domain.Command) *domain.Subscription {
	t.Helper()
	sub, err := repo.Create(context.Background(), domain.Subscription{
		TenantID:     tenant,
		CallbackURL:  "https://" + tenant + ".example/hook",
		EventTypes:   eventTypes,
		DeliveryMode: "fanout",
	}, ttlSeconds)
	if err != nil {
		t.Fatalf("create subscription of %q: %v", tenant, err)
	}
	return sub
}

func openSubscriptions(t *testing.T, db *DB) *subscriptionRepo {
	t.Helper()
	repo, ok := NewSubscriptionRepository(db, time.UTC).(*subscriptionRepo)
	if !ok {
		t.Fatal("NewSubscriptionRepository did not return the Pebble repository")
	}
	return repo
}

// activeIDs lists the subscriptions ListActive returns for (cmd, tenant).
func activeIDs(t *testing.T, repo *subscriptionRepo, cmd domain.Command, tenant string) []string {
	t.Helper()
	subs, err := repo.ListActive(context.Background(), cmd, tenant, time.Now())
	if err != nil {
		t.Fatalf("ListActive(%s, %q): %v", cmd, tenant, err)
	}
	ids := make([]string, 0, len(subs))
	for _, sub := range subs {
		if sub.TenantID != tenant {
			t.Fatalf("ListActive(%s, %q) returned a subscription of %q", cmd, tenant, sub.TenantID)
		}
		ids = append(ids, sub.ID)
	}
	sort.Strings(ids)
	return ids
}

func TestSubscriptionLookupsSeeOnlyTheTenant(t *testing.T) {
	ctx := context.Background()
	repo := openSubscriptions(t, openTestDB(t))
	a1 := subscribe(t, repo, scopeTenantA, 3600, "render", "export")
	a2 := subscribe(t, repo, scopeTenantA, 3600, "render")
	b1 := subscribe(t, repo, scopeTenantB, 3600, "render")

	wantA := []string{a1.ID, a2.ID}
	sort.Strings(wantA)
	if got := activeIDs(t, repo, "render", scopeTenantA); strings.Join(got, ",") != strings.Join(wantA, ",") {
		t.Fatalf("tenant A render subscriptions = %v, want %v", got, wantA)
	}
	if got := activeIDs(t, repo, "render", scopeTenantB); len(got) != 1 || got[0] != b1.ID {
		t.Fatalf("tenant B render subscriptions = %v, want [%s]", got, b1.ID)
	}
	if got := activeIDs(t, repo, "export", scopeTenantA); len(got) != 1 || got[0] != a1.ID {
		t.Fatalf("tenant A export subscriptions = %v, want [%s]", got, a1.ID)
	}
	for _, tenant := range []string{scopeTenantB, "tenant-c", ""} {
		if got := activeIDs(t, repo, "export", tenant); len(got) != 0 {
			t.Fatalf("tenant %q sees export subscriptions %v", tenant, got)
		}
	}

	checks := []struct {
		cmd    domain.Command
		tenant string
		want   bool
	}{
		{"render", scopeTenantA, true},
		{"render", scopeTenantB, true},
		{"RENDER", scopeTenantB, true}, // commands name queues without case
		{"export", scopeTenantA, true},
		{"export", scopeTenantB, false},
		{"render", "tenant-c", false},
		{"render", "", false},
		{"billing", scopeTenantA, false},
	}
	for _, c := range checks {
		if got := repo.HasActive(ctx, c.cmd, c.tenant); got != c.want {
			t.Errorf("HasActive(%s, %q) = %v, want %v", c.cmd, c.tenant, got, c.want)
		}
	}
}

// TestHasActiveIsFreeWithoutSubscriptions: the check on the create path
// allocates nothing (a storage read would), with no subscription at all and
// with subscriptions of other tenants and commands.
func TestHasActiveIsFreeWithoutSubscriptions(t *testing.T) {
	ctx := context.Background()
	repo := openSubscriptions(t, openTestDB(t))
	check := func(label string, want bool, cmd domain.Command, tenant string) {
		t.Helper()
		got := false
		allocs := testing.AllocsPerRun(200, func() { got = repo.HasActive(ctx, cmd, tenant) })
		if got != want || allocs != 0 {
			t.Fatalf("%s: HasActive = %v with %.0f allocations, want %v with none", label, got, allocs, want)
		}
	}
	check("no subscription anywhere", false, "render", scopeTenantA)
	if repo.indexed.Load() != 0 {
		t.Fatalf("indexed = %d with no subscription", repo.indexed.Load())
	}
	subscribe(t, repo, scopeTenantB, 3600, "render")
	subscribe(t, repo, scopeTenantA, 3600, "export")
	check("another tenant subscribed to the command", false, "render", scopeTenantA)
	check("the tenant subscribed to another command", false, "render", "tenant-c")
	check("the tenant subscribed", true, "render", scopeTenantB)
}

// TestSubscriptionWithoutATenantMatchesNothing: what a release up to v0.5.15
// stored (no tenant in the body, an empty index value) notifies no task,
// cannot be renewed by anyone and leaves by its TTL.
func TestSubscriptionWithoutATenantMatchesNothing(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := openSubscriptions(t, db)
	old := subscribe(t, repo, "", 3600, "render")
	if body, err := db.Get(keySub(old.ID)); err != nil || strings.Contains(string(body), "tenantId") {
		t.Fatalf("stored body %s, %v; want the shape of an older release (no tenant)", body, err)
	}

	for _, tenant := range []string{scopeTenantA, scopeTenantB, ""} {
		if repo.HasActive(ctx, "render", tenant) {
			t.Fatalf("HasActive(render, %q) is true for a subscription without a tenant", tenant)
		}
		if got := activeIDs(t, repo, "render", tenant); len(got) != 0 {
			t.Fatalf("tenant %q is notified through a subscription without a tenant: %v", tenant, got)
		}
		if _, err := repo.Heartbeat(ctx, old.ID, tenant, 3600); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("heartbeat as %q: %v, want ErrNotFound", tenant, err)
		}
	}
	if repo.indexed.Load() != 0 {
		t.Fatalf("a subscription without a tenant was counted: indexed = %d", repo.indexed.Load())
	}
	// It still expires: cleanup past its TTL removes body and index entry.
	if n, err := repo.CleanupExpired(ctx, 100, old.ExpiresAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("cleanup = %d, %v; want the expired subscription removed", n, err)
	}
	if _, err := repo.Get(ctx, old.ID); err == nil {
		t.Fatal("the subscription outlived its TTL")
	}
}

func TestSubscriptionHeartbeatNeedsItsTenant(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	repo := openSubscriptions(t, db)
	sub := subscribe(t, repo, scopeTenantA, 60, "render", "export")
	before, err := db.Get(keySub(sub.ID))
	if err != nil {
		t.Fatal(err)
	}

	_, unknown := repo.Heartbeat(ctx, "no-such-subscription", scopeTenantB, 3600)
	for _, tenant := range []string{scopeTenantB, "", "tenant-a-2"} {
		got, err := repo.Heartbeat(ctx, sub.ID, tenant, 3600)
		if got != nil || err == nil || err.Error() != unknown.Error() {
			t.Fatalf("heartbeat as %q: %+v, %v; want the answer for an unknown subscription (%v)", tenant, got, err, unknown)
		}
	}
	if after, err := db.Get(keySub(sub.ID)); err != nil || string(after) != string(before) {
		t.Fatalf("the subscription changed:\n before %s\n after  %s (%v)", before, after, err)
	}

	renewed, err := repo.Heartbeat(ctx, sub.ID, scopeTenantA, 3600)
	if err != nil || !renewed.ExpiresAt.After(sub.ExpiresAt) || renewed.TenantID != scopeTenantA {
		t.Fatalf("owner heartbeat = %+v, %v", renewed, err)
	}
	// The renewed entries keep the tenant: the listing still finds them,
	// and the counters did not move.
	for _, cmd := range []domain.Command{"render", "export"} {
		if got := activeIDs(t, repo, cmd, scopeTenantA); len(got) != 1 || got[0] != sub.ID {
			t.Fatalf("after the heartbeat, %s subscriptions = %v", cmd, got)
		}
	}
	if repo.indexed.Load() != 2 {
		t.Fatalf("indexed = %d after a heartbeat, want 2", repo.indexed.Load())
	}
}

// TestSubscriptionCountersFollowTheIndex: the counters are rebuilt per tenant
// when the store opens, count a repeated event type once, and return to zero
// when cleanup removes the entries.
func TestSubscriptionCountersFollowTheIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	repo := openSubscriptions(t, db)
	subscribe(t, repo, scopeTenantA, 3600, "RENDER", "render", "export")
	subscribe(t, repo, scopeTenantB, 3600, "render")
	subscribe(t, repo, "", 3600, "render")
	if repo.indexed.Load() != 3 {
		t.Fatalf("indexed = %d, want 3 (render and export of A, render of B)", repo.indexed.Load())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(Options{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reopened := openSubscriptions(t, db)
	if reopened.indexed.Load() != 3 {
		t.Fatalf("after reopening, indexed = %d, want 3", reopened.indexed.Load())
	}
	for tenant, want := range map[string]bool{scopeTenantA: true, scopeTenantB: false, "": false} {
		if got := reopened.HasActive(ctx, "EXPORT", tenant); got != want {
			t.Errorf("after reopening, HasActive(EXPORT, %q) = %v, want %v", tenant, got, want)
		}
	}
	if !reopened.HasActive(ctx, "render", scopeTenantB) || !reopened.HasActive(ctx, "Render", scopeTenantA) {
		t.Error("after reopening, a tenant lost its render subscription")
	}

	if n, err := reopened.CleanupExpired(ctx, 100, time.Now().Add(2*time.Hour)); err != nil || n != 4 {
		t.Fatalf("cleanup = %d, %v; want the four index entries removed", n, err)
	}
	if reopened.indexed.Load() != 0 || reopened.HasActive(ctx, "render", scopeTenantA) || reopened.HasActive(ctx, "render", scopeTenantB) {
		t.Fatalf("after cleanup, indexed = %d and a tenant still looks subscribed", reopened.indexed.Load())
	}
	// Removing entries this process never counted keeps the total at zero.
	reopened.addActive(scopeOf("render", scopeTenantA), -1)
	if reopened.indexed.Load() != 0 {
		t.Fatalf("indexed = %d after an uncounted removal, want 0", reopened.indexed.Load())
	}
}

// TestGroupRotationIsPerTenant: a group ID is a name inside a tenant, so two
// tenants that chose the same one rotate independently.
func TestGroupRotationIsPerTenant(t *testing.T) {
	ctx := context.Background()
	repo := openSubscriptions(t, openTestDB(t))
	next := func(tenant string) int {
		t.Helper()
		idx, err := repo.NextGroupIndex(ctx, "render", tenant, "workers", 3)
		if err != nil {
			t.Fatalf("NextGroupIndex(%s): %v", tenant, err)
		}
		return idx
	}
	for want := range 3 {
		if got := next(scopeTenantA); got != want {
			t.Fatalf("tenant A turn %d = %d", want, got)
		}
	}
	// Tenant B starts its own rotation, whatever tenant A consumed.
	if got := next(scopeTenantB); got != 0 {
		t.Fatalf("tenant B first turn = %d, want 0", got)
	}
	if got := next(scopeTenantA); got != 0 {
		t.Fatalf("tenant A fourth turn = %d, want 0", got)
	}
	if got := next(scopeTenantB); got != 1 {
		t.Fatalf("tenant B second turn = %d, want 1", got)
	}
}
