package task

import (
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// IdempotencyKeySeparator separates the components of a stored idempotency
// key. A key chosen by a client may not contain it (ValidIdempotencyKey), so
// a client cannot write a component boundary.
const IdempotencyKeySeparator = "\x00"

// The idempotency index maps a stored key to a task ID. A key chosen by a
// client is scoped by the tenant of its token (ADR 0018 rule 3), so two
// tenants can use the same key without meeting. The index holds five forms:
//
//	legacy    <key>                              written up to v0.5.15
//	tenant    <tenant> NUL <key>                 TenantIdempotencyKey
//	binding   <tenant> NUL <eventType> NUL <key> BindingIdempotencyKey
//	schedule  NUL "schedule" NUL <id> NUL <slot> schedule.SlotKey
//	keyed     NUL "keyed" NUL <command> NUL <concurrencyKey> NUL <tenant or
//	          binding form>                      KeyedIdempotencyKey
//
// No two forms produce the same stored key, and inside a form no two
// different inputs do. The proof rests on four facts: a client key contains
// no NUL; the tenant and the event type come from a verified token and match
// [a-z0-9-]+, so they contain no NUL either; a schedule ID and a slot time
// contain none; and the command and the concurrency key of a task that has one
// follow the rule of task IDs, which allows none. A stored key therefore has
// exactly as many NULs as its form writes: 0 (legacy), 1 (tenant), 2 (binding),
// 3 (schedule), or 5 and 6 (keyed, around the tenant or the binding form). Two
// keys of different forms differ in that count, and two keys of one form split
// on NUL into the same components only when the inputs were equal.

// ValidIdempotencyKey reports whether a client may use key as an idempotency
// key. Every transport checks it before it builds a stored key.
func ValidIdempotencyKey(key string) bool {
	return !strings.Contains(key, IdempotencyKeySeparator)
}

// TenantIdempotencyKey returns the key the index stores for an idempotency
// key a client of tenantID chose. An empty key stays empty: the create
// carries no idempotency key.
func TenantIdempotencyKey(tenantID, key string) string {
	if key == "" {
		return ""
	}
	return tenantID + IdempotencyKeySeparator + key
}

// BindingIdempotencyKey returns the key the index stores for an idempotency
// key chosen with a binding-scoped token: one namespace per tenant and event
// type (ADR 0003). An empty key stays empty.
func BindingIdempotencyKey(tenantID, eventType, key string) string {
	if key == "" {
		return ""
	}
	return tenantID + IdempotencyKeySeparator + eventType + IdempotencyKeySeparator + key
}

// KeyedIdempotencyKey returns the key the index stores for the task of a
// concurrency key, where stored is the one it would have without. The idempotency
// key counts within the concurrency key: together with another one it names
// another task. One shard decides a create, and it has to be the one that holds
// the tasks of the concurrency key. The command is in lower case, as in the names
// of the queues. An empty stored key stays empty.
func KeyedIdempotencyKey(cmd domain.Command, concurrencyKey, stored string) string {
	if stored == "" || concurrencyKey == "" {
		return stored
	}
	return strings.Join([]string{"", "keyed", strings.ToLower(string(cmd)), concurrencyKey, stored}, IdempotencyKeySeparator)
}

// LegacyIdempotencyKey returns the key releases up to v0.5.15 stored for the
// client key inside stored, and whether stored has the tenant form of
// tenantID at all. It is how a lookup that misses the tenant form finds a
// mapping written before the upgrade; the caller accepts that mapping only
// for a task of tenantID. The other forms never had a legacy form, and none of
// them is in the tenant form, so they report false.
func LegacyIdempotencyKey(stored, tenantID string) (string, bool) {
	n := len(tenantID)
	if len(stored) <= n+len(IdempotencyKeySeparator) || stored[:n] != tenantID || stored[n:n+len(IdempotencyKeySeparator)] != IdempotencyKeySeparator {
		return "", false
	}
	key := stored[n+len(IdempotencyKeySeparator):]
	if !ValidIdempotencyKey(key) {
		return "", false
	}
	return key, true
}
