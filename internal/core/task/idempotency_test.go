package task_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestIdempotencyKeyForms(t *testing.T) {
	t.Parallel()
	if got := task.TenantIdempotencyKey("acme", "order-42"); got != "acme\x00order-42" {
		t.Errorf("tenant form = %q", got)
	}
	if got := task.BindingIdempotencyKey("acme", "invoices", "order-42"); got != "acme\x00invoices\x00order-42" {
		t.Errorf("binding form = %q", got)
	}
	// A create without a key stays without one, whoever sends it.
	if task.TenantIdempotencyKey("acme", "") != "" || task.BindingIdempotencyKey("acme", "invoices", "") != "" {
		t.Error("an empty client key produced a stored key")
	}
	// Two tenants, and two topics of one tenant, never share a stored key.
	if task.TenantIdempotencyKey("acme", "k") == task.TenantIdempotencyKey("globex", "k") {
		t.Error("two tenants share a stored key")
	}
	if task.BindingIdempotencyKey("acme", "a", "k") == task.BindingIdempotencyKey("acme", "b", "k") {
		t.Error("two topics of one tenant share a stored key")
	}
}

func TestKeyedIdempotencyKey(t *testing.T) {
	t.Parallel()
	stored := task.TenantIdempotencyKey("acme", "order-42")
	if got := task.KeyedIdempotencyKey("Render", "customer-1", stored); got != "\x00keyed\x00render\x00customer-1\x00acme\x00order-42" {
		t.Errorf("keyed form = %q", got)
	}
	// A command names one queue in every spelling.
	if task.KeyedIdempotencyKey("Render", "customer-1", stored) != task.KeyedIdempotencyKey("render", "customer-1", stored) {
		t.Error("two spellings of a command have two stored keys")
	}
	if got := task.KeyedIdempotencyKey("render", "", stored); got != stored {
		t.Errorf("without a concurrency key = %q, want %q", got, stored)
	}
	if got := task.KeyedIdempotencyKey("render", "customer-1", ""); got != "" {
		t.Errorf("without an idempotency key = %q", got)
	}
}

func TestValidIdempotencyKeyRefusesOnlyNUL(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"", "order-42", "a b", "tenant/key", "ünïcödé", strings.Repeat("k", 4096)} {
		if !task.ValidIdempotencyKey(key) {
			t.Errorf("%q refused", key)
		}
	}
	for _, key := range []string{"\x00", "a\x00b", "acme\x00invoices\x00k", "k\x00"} {
		if task.ValidIdempotencyKey(key) {
			t.Errorf("%q accepted", key)
		}
	}
}

func TestLegacyIdempotencyKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, stored, tenant, want string
		ok                         bool
	}{
		{"tenant form", "acme\x00order-42", "acme", "order-42", true},
		{"client key with spaces and slashes", "acme\x00a b/c", "acme", "a b/c", true},
		{"tenant form of another tenant", "globex\x00order-42", "acme", "", false},
		{"tenant that is a prefix of the stored one", "acme-eu\x00k", "acme", "", false},
		{"tenant that extends the stored one", "acme\x00k", "acme-eu", "", false},
		{"binding form", "acme\x00invoices\x00order-42", "acme", "", false},
		{"schedule form", schedule.SlotKey("acme.nightly", time.Unix(0, 0)), "acme", "", false},
		{"keyed form", task.KeyedIdempotencyKey("render", "customer-1", "acme\x00order-42"), "acme", "", false},
		{"tenant-less caller, keyed form", task.KeyedIdempotencyKey("render", "customer-1", "\x00order-42"), "", "", false},
		{"legacy form", "order-42", "acme", "", false},
		{"legacy key that starts like the tenant", "acme-order", "acme", "", false},
		{"no client key after the separator", "acme\x00", "acme", "", false},
		{"empty stored key", "", "acme", "", false},
		{"tenant-less caller, tenant-less form", "\x00order-42", "", "order-42", true},
		{"tenant-less caller, schedule form", schedule.SlotKey("acme.nightly", time.Unix(0, 0)), "", "", false},
		{"tenant-less caller, legacy form", "order-42", "", "", false},
	}
	for _, tt := range tests {
		got, ok := task.LegacyIdempotencyKey(tt.stored, tt.tenant)
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: LegacyIdempotencyKey(%q, %q) = %q, %v; want %q, %v", tt.name, tt.stored, tt.tenant, got, ok, tt.want, tt.ok)
		}
	}
	// The legacy key of a tenant form is the client key it was built from.
	if got, ok := task.LegacyIdempotencyKey(task.TenantIdempotencyKey("acme", "order-42"), "acme"); !ok || got != "order-42" {
		t.Errorf("round trip = %q, %v", got, ok)
	}
}

// labelPattern is the grammar of a verified tenant ID and event type.
var labelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// TestIdempotencyKeyFormsNeverCollide checks the proof in idempotency.go on
// values chosen to sit at the boundaries between the forms: every form of
// every input is a different stored key, and a form is recognized by the
// number of NULs it holds.
func TestIdempotencyKeyFormsNeverCollide(t *testing.T) {
	t.Parallel()
	labels := []string{"a", "acme", "acme-eu", "b", "invoices", "schedule", "a-b", "b-c"}
	keys := []string{"k", "order-42", "acme", "invoices", "schedule", "a b", "acme.nightly", "acme-eu", "é", "1970-01-01T00:00:00Z"}
	seen := map[string]string{}
	add := func(stored, origin string, nuls int) {
		t.Helper()
		if got := strings.Count(stored, task.IdempotencyKeySeparator); got != nuls {
			t.Fatalf("%s = %q holds %d NULs, want %d", origin, stored, got, nuls)
		}
		if other, dup := seen[stored]; dup {
			t.Fatalf("%s and %s share the stored key %q", origin, other, stored)
		}
		seen[stored] = origin
	}
	keyed := func(stored, origin string, nuls int) {
		t.Helper()
		add(stored, origin, nuls)
		for _, cmd := range []domain.Command{"k", "acme", "keyed", "render"} {
			for _, concurrencyKey := range []string{"k", "acme", "keyed", "customer-1"} {
				add(task.KeyedIdempotencyKey(cmd, concurrencyKey, stored), "keyed("+string(cmd)+","+concurrencyKey+","+origin+")", nuls+4)
			}
		}
	}
	for _, key := range keys {
		add(key, "legacy("+key+")", 0)
		for _, tenant := range labels {
			keyed(task.TenantIdempotencyKey(tenant, key), "tenant("+tenant+","+key+")", 1)
			for _, eventType := range labels {
				keyed(task.BindingIdempotencyKey(tenant, eventType, key), "binding("+tenant+","+eventType+","+key+")", 2)
			}
		}
	}
	for _, tenant := range labels {
		for _, name := range labels {
			id := tenant + "." + name
			add(schedule.SlotKey(id, time.Unix(0, 0)), "schedule("+id+")", 3)
		}
	}
}

// FuzzIdempotencyKeyForms looks for two accepted inputs that share a stored
// key, across the tenant, binding, keyed and legacy forms.
func FuzzIdempotencyKeyForms(f *testing.F) {
	f.Add("acme", "invoices", "order-42", "acme", "invoices", "order-42")
	f.Add("a", "b-c", "d", "a-b", "c", "d")
	f.Add("acme", "k", "k", "acme-k", "k", "k")
	f.Fuzz(func(t *testing.T, tenant1, event1, key1, tenant2, event2, key2 string) {
		for _, label := range []string{tenant1, event1, tenant2, event2} {
			if !labelPattern.MatchString(label) {
				return
			}
		}
		if !task.ValidIdempotencyKey(key1) || !task.ValidIdempotencyKey(key2) || key1 == "" || key2 == "" {
			return
		}
		t1, t2 := task.TenantIdempotencyKey(tenant1, key1), task.TenantIdempotencyKey(tenant2, key2)
		if (t1 == t2) != (tenant1 == tenant2 && key1 == key2) {
			t.Fatalf("tenant forms: (%q,%q)=%q vs (%q,%q)=%q", tenant1, key1, t1, tenant2, key2, t2)
		}
		b1, b2 := task.BindingIdempotencyKey(tenant1, event1, key1), task.BindingIdempotencyKey(tenant2, event2, key2)
		if (b1 == b2) != (tenant1 == tenant2 && event1 == event2 && key1 == key2) {
			t.Fatalf("binding forms: (%q,%q,%q)=%q vs (%q,%q,%q)=%q", tenant1, event1, key1, b1, tenant2, event2, key2, b2)
		}
		if t1 == b2 || t1 == key2 || b1 == key2 {
			t.Fatalf("forms collide: tenant %q, binding %q, legacy %q", t1, b2, key2)
		}
		if legacy, ok := task.LegacyIdempotencyKey(t1, tenant1); !ok || legacy != key1 {
			t.Fatalf("LegacyIdempotencyKey(%q, %q) = %q, %v; want %q", t1, tenant1, legacy, ok, key1)
		}
		if _, ok := task.LegacyIdempotencyKey(b1, tenant1); ok {
			t.Fatalf("binding form %q read as a tenant form", b1)
		}
		if _, ok := task.LegacyIdempotencyKey(t2, tenant1); ok && tenant1 != tenant2 {
			t.Fatalf("tenant form %q of %q read as a form of %q", t2, tenant2, tenant1)
		}
		// The labels serve as a command and as a concurrency key too.
		k1, k2 := task.KeyedIdempotencyKey(domain.Command(event1), tenant2, t1), task.KeyedIdempotencyKey(domain.Command(event2), tenant1, t2)
		if (k1 == k2) != (event1 == event2 && tenant1 == tenant2 && key1 == key2) {
			t.Fatalf("keyed forms: %q vs %q", k1, k2)
		}
		if k1 == t2 || k1 == b2 || k1 == key2 || k1 == task.KeyedIdempotencyKey(domain.Command(event2), tenant1, b2) {
			t.Fatalf("the keyed form %q is also another form of (%q,%q,%q)", k1, tenant2, event2, key2)
		}
	})
}
