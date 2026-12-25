package tasks

import (
	"regexp"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
)

// labelPattern mirrors the verified tid and eventTypes[0] grammar.
var labelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// FuzzStorageIdempotencyKey checks the stored key is injective for every
// token kind: two accepted (tid, eventType, key) triples of binding tokens,
// and two accepted (tid, key) pairs of other tokens, share a stored key only
// when they are equal, and no key of one kind equals a key of the other or a
// key in the form releases up to v0.5.15 stored (the client key alone).
func FuzzStorageIdempotencyKey(f *testing.F) {
	f.Add("conveste", "topic-a", "order-42", "conveste", "topic-b", "order-42")
	f.Add("a", "b-c", "d", "a-b", "c", "d")
	f.Add("t", "e", "x", "t", "e", "x")
	f.Fuzz(func(t *testing.T, tid1, evt1, key1, tid2, evt2, key2 string) {
		for _, label := range []string{tid1, evt1, tid2, evt2} {
			if !labelPattern.MatchString(label) {
				return
			}
		}
		if !validIdempotencyKey(key1) || !validIdempotencyKey(key2) || key1 == "" || key2 == "" {
			return
		}
		s1 := &authclaims.BindingScope{TenantID: tid1, EventType: evt1}
		s2 := &authclaims.BindingScope{TenantID: tid2, EventType: evt2}
		k1, k2 := storageIdempotencyKey(s1, tid1, key1), storageIdempotencyKey(s2, tid2, key2)
		same := tid1 == tid2 && evt1 == evt2 && key1 == key2
		if (k1 == k2) != same {
			t.Fatalf("namespace collision: (%q,%q,%q)=%q vs (%q,%q,%q)=%q", tid1, evt1, key1, k1, tid2, evt2, key2, k2)
		}
		p1, p2 := storageIdempotencyKey(nil, tid1, key1), storageIdempotencyKey(nil, tid2, key2)
		if (p1 == p2) != (tid1 == tid2 && key1 == key2) {
			t.Fatalf("tenant collision: (%q,%q)=%q vs (%q,%q)=%q", tid1, key1, p1, tid2, key2, p2)
		}
		if k1 == p2 || k1 == key2 || p1 == key2 {
			t.Fatalf("forms collide: binding %q, tenant %q, client key %q", k1, p2, key2)
		}
	})
}
