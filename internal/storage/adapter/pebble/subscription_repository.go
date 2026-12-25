package pebble

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Subscription key layout. Like the queue keys, lowercased command names
// keep the schema uniform with the Redis backend (so admin dashboards see
// equivalent labels).
//
//	codeq/sub/<id>                                  → JSON Subscription
//	codeq/sub_event/<cmd>/<expires_be8>/<id>        → tenant of the subscription
//	codeq/sub_throttle/<id>                         → last-notify-unix-nano (be8)
//	codeq/sub_rr/<cmd>/<tenant>/<group>             → next-index (be8)
//
// Embedding expiry in the sub_event key as a big-endian score lets
// ListActive range-scan only the still-active members in O(active) without
// a separate "by-expiry" index.
//
// A subscription belongs to the tenant of the token that created it (ADR
// 0018). The tenant is in the body and repeated as the value of every
// sub_event entry, so a listing for one tenant skips the entries of the
// others without reading their bodies, and the in-memory counters can be
// rebuilt and kept per tenant from the index alone. Releases up to v0.5.15
// wrote an empty value and no tenant in the body: such a subscription
// matches no task and no caller, and expires by its TTL.

const (
	pSub         = "codeq/sub/"
	pSubEvent    = "codeq/sub_event/"
	pSubThrottle = "codeq/sub_throttle/"
	pSubRR       = "codeq/sub_rr/"
)

func keySub(id string) []byte { return []byte(pSub + id) }
func keySubEvent(cmd domain.Command, expiresAtUnix uint64, id string) []byte {
	base := pSubEvent + strings.ToLower(string(cmd)) + "/"
	k := make([]byte, 0, len(base)+8+1+len(id))
	k = append(k, base...)
	k = append(k, be8(expiresAtUnix)...)
	k = append(k, '/')
	k = append(k, id...)
	return k
}

func prefixSubEvent(cmd domain.Command) (lower, upper []byte) {
	p := []byte(pSubEvent + strings.ToLower(string(cmd)) + "/")
	return p, prefixUpper(p)
}
func keySubThrottle(id string) []byte { return []byte(pSubThrottle + id) }

// keySubRR is the round-robin counter of one delivery group. A group ID is a
// name a client chose, so the key carries the tenant: two tenants with the
// same group ID rotate independently.
func keySubRR(cmd domain.Command, tenantID, groupID string) []byte {
	return []byte(pSubRR + strings.ToLower(string(cmd)) + "/" + tenantSeg(tenantID) + "/" + groupID)
}

// parseSubEventKey extracts (expiresAtUnix, id) from a sub_event key.
func parseSubEventKey(cmd domain.Command, k []byte) (expiresAtUnix uint64, id string, ok bool) {
	base := pSubEvent + strings.ToLower(string(cmd)) + "/"
	if !strings.HasPrefix(string(k), base) {
		return 0, "", false
	}
	rest := k[len(base):]
	if len(rest) < 9 {
		return 0, "", false
	}
	expiresAtUnix = beUint64(rest[:8])
	if rest[8] != '/' {
		return 0, "", false
	}
	return expiresAtUnix, string(rest[9:]), true
}

// parseSubEventKeyAny is the cmd-agnostic variant used by recovery and
// cleanup paths where the cmd is unknown up front. Key layout:
//
//	codeq/subevt/<cmd>/<expires_be8>/<id>
func parseSubEventKeyAny(k []byte) (cmd domain.Command, expiresAtUnix uint64, ok bool) {
	if !strings.HasPrefix(string(k), pSubEvent) {
		return "", 0, false
	}
	rest := k[len(pSubEvent):]
	sep := strings.IndexByte(string(rest), '/')
	if sep <= 0 {
		return "", 0, false
	}
	cmd = domain.Command(string(rest[:sep]))
	tail := rest[sep+1:]
	if len(tail) < 9 {
		return "", 0, false
	}
	expiresAtUnix = beUint64(tail[:8])
	if tail[8] != '/' {
		return "", 0, false
	}
	return cmd, expiresAtUnix, true
}

// subscriptionRepo implements repository.SubscriptionRepository.
// Notify throttling and round-robin counters are persisted to survive
// restart; the rr counter increments via Get→Set since Pebble has no
// atomic INCR. Concurrent NextGroupIndex callers serialize through an
// in-process map of mutexes (one per (cmd, tenant, group)).
type subscriptionRepo struct {
	db *DB
	tz *time.Location

	rrMu sync.Map // key string → *sync.Mutex

	// active counts the sub_event index entries of each (command, tenant)
	// and backs HasActive. Create adds one per event type and
	// CleanupExpired removes one per entry it deletes; Heartbeat replaces
	// each entry by one and changes nothing. Entries are counted whether
	// or not they have expired, exactly as cleanup removes them, so a
	// counter reaches zero only once cleanup removed every entry counted
	// in it: a positive count means "ListActive decides".
	// recoverActiveCounts rebuilds them from the index at Open.
	activeMu sync.RWMutex
	active   map[subscriptionScope]int64
	// indexed is the sum of active. Producers with no subscription
	// anywhere pay one atomic load in HasActive and nothing else.
	indexed atomic.Int64
}

// subscriptionScope names the subscriptions one notification may reach: a
// command, lowercased as in the index keys, inside a tenant.
type subscriptionScope struct {
	cmd      string
	tenantID string
}

func scopeOf(cmd domain.Command, tenantID string) subscriptionScope {
	return subscriptionScope{cmd: strings.ToLower(string(cmd)), tenantID: tenantID}
}

// NewSubscriptionRepository builds the Pebble subscription repository and
// rebuilds its in-memory counters from the index.
func NewSubscriptionRepository(db *DB, tz *time.Location) repository.SubscriptionRepository {
	r := &subscriptionRepo{db: db, tz: tz, active: make(map[subscriptionScope]int64)}
	// Best-effort recover: failures here only mean HasActive may return
	// false when subs exist, in which case the next Create call brings
	// the counter back up. The NotifyQueueReady fast-path stays correct
	// because ListActive runs against on-disk truth either way.
	_ = r.recoverActiveCounts()
	return r
}

// addActive adjusts the counter of one (command, tenant). An entry without
// a tenant is not counted: it can match no task. A counter never goes below
// zero, and indexed moves by what the counter actually moved, so it stays
// the sum of the counters even when an entry this process never counted
// (one replicated from another node) is removed.
func (r *subscriptionRepo) addActive(scope subscriptionScope, delta int64) {
	if scope.tenantID == "" {
		return
	}
	r.activeMu.Lock()
	prev := r.active[scope]
	next := max(prev+delta, 0)
	if next > 0 {
		r.active[scope] = next
	} else {
		delete(r.active, scope)
	}
	r.activeMu.Unlock()
	r.indexed.Add(next - prev)
}

// recoverActiveCounts scans every subscription event entry at startup
// and seeds the counters. Cost is O(N) over all subs once at
// Open; later writes maintain the counters incrementally.
func (r *subscriptionRepo) recoverActiveCounts() error {
	lower := []byte(pSubEvent)
	upper := prefixUpper(lower)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return err
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		cmd, _, ok := parseSubEventKeyAny(it.Key())
		if !ok {
			continue
		}
		r.addActive(scopeOf(cmd, string(it.Value())), 1)
	}
	return it.Error()
}

func (r *subscriptionRepo) now() time.Time { return time.Now().In(r.tz) }

// Create stores a subscription of sub.TenantID and indexes it under each of
// its event types, with the tenant as the value of every index entry.
func (r *subscriptionRepo) Create(ctx context.Context, sub domain.Subscription, ttlSeconds int) (*domain.Subscription, error) {
	if sub.ID == "" {
		sub.ID = uuid.NewString()
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 60
	}
	now := r.now()
	sub.CreatedAt = now
	_ = now // Subscription has no UpdatedAt field
	sub.ExpiresAt = now.Add(time.Duration(ttlSeconds) * time.Second)
	subJSON, _ := sonic.Marshal(sub)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(keySub(sub.ID), subJSON, nil); err != nil {
		return nil, err
	}
	scopes := indexScopes(&sub)
	for _, scope := range scopes {
		if err := b.Set(keySubEvent(domain.Command(scope.cmd), unixSeconds(sub.ExpiresAt), sub.ID), []byte(sub.TenantID), nil); err != nil {
			return nil, err
		}
	}
	if err := r.db.CommitBatch(b); err != nil {
		return nil, err
	}
	// Count the new entries after the durable commit so a failed commit
	// doesn't leave the counters ahead of disk truth.
	for _, scope := range scopes {
		r.addActive(scope, 1)
	}
	return &sub, nil
}

// indexScopes returns one scope per index entry of sub: its event types,
// lowercased as the keys are and without repeats, inside its tenant.
func indexScopes(sub *domain.Subscription) []subscriptionScope {
	scopes := make([]subscriptionScope, 0, len(sub.EventTypes))
	seen := make(map[string]struct{}, len(sub.EventTypes))
	for _, evt := range sub.EventTypes {
		scope := scopeOf(evt, sub.TenantID)
		if _, dup := seen[scope.cmd]; dup {
			continue
		}
		seen[scope.cmd] = struct{}{}
		scopes = append(scopes, scope)
	}
	return scopes
}

// errNoSubscription answers for a subscription that the tenant does not have.
var errNoSubscription = domain.ErrNotFound.Withf("no such subscription")

// Heartbeat extends a subscription of tenantID. A subscription of another
// tenant, or one stored without a tenant, fails exactly as an unknown one
// does, and is left as it is.
func (r *subscriptionRepo) Heartbeat(ctx context.Context, id, tenantID string, ttlSeconds int) (*domain.Subscription, error) {
	if ttlSeconds <= 0 {
		ttlSeconds = 60
	}
	// The body read here names the index entries to replace.
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return nil, err
	}
	sub, err := r.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.TenantID == "" || sub.TenantID != tenantID {
		return nil, errNoSubscription
	}
	now := r.now()
	oldExpires := unixSeconds(sub.ExpiresAt)
	_ = now // Subscription has no UpdatedAt field
	sub.ExpiresAt = now.Add(time.Duration(ttlSeconds) * time.Second)
	newExpires := unixSeconds(sub.ExpiresAt)
	subJSON, _ := sonic.Marshal(sub)

	b := r.db.Batch()
	defer b.Close()
	if err := b.Set(keySub(id), subJSON, nil); err != nil {
		return nil, err
	}
	// Rewrite per-event index entries under the new expiry score (delete
	// old, insert new). Cheaper than scanning to find old entries since we
	// already know the prior ExpiresAt. One entry replaces one entry, so
	// the counters do not change.
	for _, scope := range indexScopes(sub) {
		if err := b.Delete(keySubEvent(domain.Command(scope.cmd), oldExpires, id), nil); err != nil {
			return nil, err
		}
		if err := b.Set(keySubEvent(domain.Command(scope.cmd), newExpires, id), []byte(sub.TenantID), nil); err != nil {
			return nil, err
		}
	}
	if err := r.db.CommitBatch(b); err != nil {
		return nil, err
	}
	return sub, nil
}

// Get returns the stored subscription, or an error with the code of
// domain.ErrNotFound.
func (r *subscriptionRepo) Get(ctx context.Context, id string) (*domain.Subscription, error) {
	v, err := r.db.Get(keySub(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errNoSubscription
		}
		return nil, err
	}
	var s domain.Subscription
	if err := sonic.Unmarshal(v, &s); err != nil {
		return nil, fmt.Errorf("unmarshal subscription: %w", err)
	}
	return &s, nil
}

// HasActive is the in-memory fast path consulted by NotifyQueueReady
// to skip the expensive Pebble iter when tenantID has no subscription for
// cmd. With no subscription indexed at all it is one atomic load; otherwise
// one map lookup under a read lock. The counters can lag actual disk truth
// by a few ms (Create bumps them after CommitBatch, CleanupExpired
// decrements after delete), and a crash loses them entirely —
// recoverActiveCounts at Open() rebuilds them. Caller MUST still treat
// ListActive as authoritative; this is purely an optimization to make
// configurations without subscriptions free.
func (r *subscriptionRepo) HasActive(ctx context.Context, cmd domain.Command, tenantID string) bool {
	if tenantID == "" || r.indexed.Load() == 0 {
		return false
	}
	scope := scopeOf(cmd, tenantID)
	r.activeMu.RLock()
	n := r.active[scope]
	r.activeMu.RUnlock()
	return n > 0
}

// ListActive returns the unexpired subscriptions of tenantID for cmd. An
// index entry of another tenant, or one without a tenant, is skipped by its
// value before its body is read; the tenant in the body decides.
func (r *subscriptionRepo) ListActive(ctx context.Context, cmd domain.Command, tenantID string, now time.Time) ([]domain.Subscription, error) {
	if tenantID == "" {
		return nil, nil
	}
	lower, upper := prefixSubEvent(cmd)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	nowUnix := unixSeconds(now)
	out := make([]domain.Subscription, 0, 16)
	for valid := it.First(); valid; valid = it.Next() {
		expires, id, ok := parseSubEventKey(cmd, it.Key())
		if !ok {
			continue
		}
		// Expired entries are skipped here and left to CleanupExpired so
		// we don't write inside an iterator.
		if expires < nowUnix || string(it.Value()) != tenantID {
			continue
		}
		sub, err := r.Get(ctx, id)
		if err != nil || sub.TenantID != tenantID {
			continue
		}
		out = append(out, *sub)
	}
	return out, nil
}

// AllowNotify implements per-subscription notification throttling: a
// notify is allowed only if minIntervalSeconds have elapsed since the
// previous one for this subscription. The throttle counter is persisted
// so an in-flight notify isn't lost across restarts.
func (r *subscriptionRepo) AllowNotify(ctx context.Context, id string, minIntervalSeconds int) (bool, error) {
	if minIntervalSeconds <= 0 {
		return true, nil
	}
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return false, err
	}
	key := keySubThrottle(id)
	now := r.now().UnixNano()
	minIntervalNanos := int64(minIntervalSeconds) * int64(time.Second)

	v, err := r.db.Get(key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if err == nil && len(v) >= 8 {
		last, valid := storedInt64(beUint64(v))
		if !valid {
			return false, fmt.Errorf("invalid throttle timestamp for subscription %q", id)
		}
		if now-last < minIntervalNanos {
			return false, nil
		}
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], nonNegativeInt64(now))
	if err := r.db.Set(key, buf[:]); err != nil {
		return false, err
	}
	return true, nil
}

func (r *subscriptionRepo) AllowNotifyBatch(ctx context.Context, subs []domain.Subscription) (map[string]bool, error) {
	out := make(map[string]bool, len(subs))
	for _, s := range subs {
		ok, err := r.AllowNotify(ctx, s.ID, s.MinIntervalSeconds)
		if err != nil {
			return nil, err
		}
		out[s.ID] = ok
	}
	return out, nil
}

// NextGroupIndex returns the next index in a round-robin counter for a
// (cmd, tenant, groupID) triple, modulo mod. Get-Set is serialized per key
// via an in-process mutex; this is only a hot path when many workers share
// a group, which is the rarer multi-tenant fanout scenario.
func (r *subscriptionRepo) NextGroupIndex(ctx context.Context, cmd domain.Command, tenantID, groupID string, mod int) (int, error) {
	if mod <= 0 {
		return 0, nil
	}
	key := keySubRR(cmd, tenantID, groupID)
	muRaw, _ := r.rrMu.LoadOrStore(string(key), &sync.Mutex{})
	mu := muRaw.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		return 0, err
	}
	v, err := r.db.Get(key)
	current := uint64(0)
	if err == nil && len(v) >= 8 {
		current = beUint64(v)
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	next := current + 1
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], next)
	if err := r.db.Set(key, buf[:]); err != nil {
		return 0, err
	}
	return int(current % uint64(mod)), nil // #nosec G115 -- modulo guarantees a value in [0, mod).
}

// CleanupExpired walks all command sub_event indexes and drops entries
// whose score < before.Unix(). Bounded by `limit` total deletions. On Raft it
// is the leader's work, once its store is current: a subscription renewed
// under the previous leader may still look expired before. A follower removes
// nothing and receives the leader's deletions.
func (r *subscriptionRepo) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	if err := r.db.RequireCurrentLeader(ctx); err != nil {
		if isNotLeader(err) {
			return 0, nil
		}
		return 0, err
	}
	if limit <= 0 {
		limit = 100
	}
	lower := []byte(pSubEvent)
	upper := prefixUpper(lower)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return 0, err
	}
	defer it.Close()

	beforeUnix := unixSeconds(before)
	cleaned := 0
	type expired struct {
		eventKey []byte
		subID    string
		scope    subscriptionScope
	}
	bucket := make([]expired, 0, limit)
	for valid := it.First(); valid && len(bucket) < limit; valid = it.Next() {
		k := append([]byte(nil), it.Key()...)
		cmd, score, ok := parseSubEventKeyAny(k)
		if !ok {
			continue
		}
		if score >= beforeUnix {
			continue
		}
		idx := strings.LastIndexByte(string(k), '/')
		if idx < 0 {
			continue
		}
		// The entry's value names the tenant whose counter it was counted in.
		bucket = append(bucket, expired{eventKey: k, subID: string(k[idx+1:]), scope: scopeOf(cmd, string(it.Value()))})
	}
	if len(bucket) == 0 {
		return 0, nil
	}

	b := r.db.Batch()
	defer b.Close()
	for _, e := range bucket {
		if err := b.Delete(e.eventKey, nil); err != nil {
			return cleaned, err
		}
		// Drop the sub body + throttle once we see the first index entry
		// for this id; idempotent on subsequent commands.
		if err := b.Delete(keySub(e.subID), nil); err != nil {
			return cleaned, err
		}
		if err := b.Delete(keySubThrottle(e.subID), nil); err != nil {
			return cleaned, err
		}
		cleaned++
	}
	if err := r.db.CommitBatch(b); err != nil {
		return 0, err
	}
	// Uncount each cleaned event entry. After the commit so a failed commit
	// doesn't drive a counter below what is on disk.
	for _, e := range bucket {
		r.addActive(e.scope, -1)
	}
	return cleaned, nil
}

// strconvAsInt placates the linter on an otherwise-unused import that the
// rest of the file might need depending on future edits.
var _ = strconv.Itoa
