// Package pebble implements QueueTopic persistence on the embedded Pebble DB.
package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

const topicKeyPrefix = "codeq/admin/topics/"

type database interface {
	RequireCurrentLeader(context.Context) error
	Get([]byte) ([]byte, error)
	Set([]byte, []byte) error
	SetAudited(context.Context, []byte, []byte) error
	DeleteAudited(context.Context, []byte) error
	Iter(lower, upper []byte) (*pebbledb.Iterator, error)
}

// TopicStore serializes catalog read-modify-write operations on one node. In
// raft mode the DB rejects followers and replicates the resulting Pebble batch,
// and a new leader reads the catalog only once it holds what the previous
// leaders committed.
//
// It holds the topics and their subscriptions (topic_subscriptions.go).
type TopicStore struct {
	db       database
	declared limits.Limits
	mu       sync.Mutex
	policyMu sync.RWMutex
	custody  func(context.Context, string, string) (bool, error)
	durable  func() bool
	// shards hold the tasks. The first one holds the catalog too.
	shards []*DB
	// publishing comes before the other locks.
	publishing topicLocks
	// cache answers Get. Upsert and Delete decide from the store itself.
	cache *topicCache
	// enforced reports whether policies are enforced, and so whether the
	// dead-letter topic of a topic matters. Nil means no.
	enforced func() bool
}

// NewTopicStore builds a tenant-scoped topic catalog over Pebble.
func NewTopicStore(db *DB, otherShards ...*DB) *TopicStore {
	dbs := append([]*DB{db}, otherShards...)
	return &TopicStore{db: db, shards: dbs, cache: db.topicCache(), enforced: db.enforcesPolicies, durable: func() bool {
		for _, shard := range dbs {
			if !shard.DurableWrites() {
				return false
			}
		}
		return true
	}, custody: func(ctx context.Context, tenant, name string) (bool, error) {
		for _, shard := range dbs {
			active, err := shard.HasAbsoluteTopicCustody(ctx, tenant, name)
			if err != nil || active {
				return active, err
			}
		}
		return false, nil
	}}
}

// SetLimits makes the store apply the quotas of topics and of their
// subscriptions. It must run before the store is used.
func (s *TopicStore) SetLimits(declared limits.Limits) { s.declared = declared }

// AcquireAbsolutePolicyRead keeps a local acceptance's final policy check and
// commit on one side of a disable/delete decision across every local shard.
func (s *TopicStore) AcquireAbsolutePolicyRead() func() {
	s.policyMu.RLock()
	return s.policyMu.RUnlock
}

// Upsert atomically creates, updates, or confirms an identical topic policy.
func (s *TopicStore) Upsert(ctx context.Context, desired queuetopic.Topic) (queuetopic.Topic, bool, bool, error) {
	publishing := s.publishing.of(desired.TenantID, desired.TopicName)
	publishing.Lock()
	defer publishing.Unlock()
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	if desired.Policy.AbsoluteExpiry && (s.durable == nil || !s.durable()) {
		return queuetopic.Topic{}, false, false, &queuetopic.ValidationError{Field: "absoluteExpiry", Message: "requires fsyncOnCommit=true on every storage member"}
	}
	if err := validateDesired(desired); err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	if err := s.checkWrite(ctx); err != nil {
		return queuetopic.Topic{}, false, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkWrite(ctx); err != nil {
		return queuetopic.Topic{}, false, false, err
	}

	current, exists, err := s.replacedBy(desired)
	if err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	if err = s.preserveAbsolutePolicy(ctx, current, &desired, exists); err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	entry := audit.FromContext(ctx)
	if exists && queuetopic.SamePolicy(current.Policy, desired.Policy) {
		entry.Versions(current.Version, current.Version)
		return current, false, false, nil
	}
	if err := s.checkDeadLetterTopic(desired); err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	if desired.Policy.AbsoluteExpiry {
		if err := s.requireNoSubscriptions(ctx, desired.TenantID, desired.TopicName); err != nil {
			return queuetopic.Topic{}, false, false, err
		}
	}

	created := !exists
	changed := exists
	if exists {
		desired.CreatedAt = current.CreatedAt
		desired.Version = current.Version + 1
	} else {
		desired.Version = 1
	}
	payload, err := json.Marshal(desired)
	if err != nil {
		return queuetopic.Topic{}, false, false, fmt.Errorf("marshal queue topic %q: %w", desired.TopicID, err)
	}
	entry.Versions(current.Version, desired.Version)
	err = s.db.SetAudited(ctx, topicKey(desired.TopicID), payload)
	s.cache.forget(topicName{tenant: desired.TenantID, name: desired.TopicName})
	if err != nil {
		return queuetopic.Topic{}, false, false, fmt.Errorf("persist queue topic %q: %w", desired.TopicID, err)
	}
	return desired, created, changed, nil
}

// replacedBy reads the topic that desired replaces. If there is none, desired is
// a new topic and has to fit into the quota of its tenant.
func (s *TopicStore) replacedBy(desired queuetopic.Topic) (queuetopic.Topic, bool, error) {
	current, exists, err := s.read(desired.TopicID)
	if err != nil || exists || s.declared.MaxTopicsPerTenant <= 0 {
		return current, exists, err
	}
	n, err := countOfTenant(s.db, topicKeyPrefix, desired.TenantID)
	if err != nil {
		return queuetopic.Topic{}, false, fmt.Errorf("count the topics of tenant %q: %w", desired.TenantID, err)
	}
	return queuetopic.Topic{}, false, countRefusal(quotaTopics, s.declared.Topic(n))
}

// checkDeadLetterTopic refuses a topic whose dead letters would come back to
// it. The caller holds s.mu, so no other topic changes meanwhile. A topic with
// absolute expiry keeps its dead letters, whatever it names.
//
// A policy that is stored already is confirmed without this check, also one
// from before v0.7.0, when a topic had to name another and nobody looked at it.
// The tasks of such a circle do not go around in it (dead_letter_routing.go).
func (s *TopicStore) checkDeadLetterTopic(desired queuetopic.Topic) error {
	if s.enforced == nil || !s.enforced() || desired.Policy.AbsoluteExpiry {
		return nil
	}
	return queuetopic.CheckDeadLetterTopic(desired.TopicName, desired.Policy.DeadLetterTopicRef, func(name string) (queuetopic.Policy, bool, error) {
		topic, exists, err := s.read(queuetopic.PhysicalID(desired.TenantID, name))
		return topic.Policy, exists, err
	})
}

func (s *TopicStore) preserveAbsolutePolicy(ctx context.Context, current queuetopic.Topic, desired *queuetopic.Topic, exists bool) error {
	if !exists || !current.Policy.AbsoluteExpiry {
		return nil
	}
	if !desired.Policy.AbsoluteExpiry {
		return s.requireEmptyAbsoluteCustody(ctx, current)
	}
	floor := current.Policy.VisibilityFloor
	if desired.Policy.VisibilityFloor != nil && (floor == nil || desired.Policy.VisibilityFloor.After(*floor)) {
		floor = desired.Policy.VisibilityFloor
	}
	if current.Policy.RetentionSeconds != desired.Policy.RetentionSeconds {
		retention := min(current.Policy.RetentionSeconds, desired.Policy.RetentionSeconds)
		cutoff := desired.UpdatedAt.Add(-time.Duration(retention) * time.Second)
		if floor == nil || cutoff.After(*floor) {
			floor = &cutoff
		}
	}
	desired.Policy.VisibilityFloor = floor
	return nil
}

// Get returns one topic within the authenticated tenant, or a NotFoundError.
// Under the command of a subscription's queue it returns the subscription, which
// governs that queue as a topic governs the queue of its name.
// The task path asks for the topic of a queue on every create, so the answer
// comes from memory once the store has given it (topicCache). The caller must
// not change what the topic points to.
func (s *TopicStore) Get(ctx context.Context, tenantID, name string) (queuetopic.Topic, error) {
	if err := ctx.Err(); err != nil {
		return queuetopic.Topic{}, err
	}
	wanted := topicName{tenant: tenantID, name: name}
	entry, writes, found := s.cache.get(wanted)
	if !found {
		topic, exists, err := s.readGoverned(tenantID, name)
		if err != nil {
			return queuetopic.Topic{}, err
		}
		entry.topic = topic
		if !exists {
			entry.missing = &queuetopic.NotFoundError{TopicID: queuetopic.PhysicalID(tenantID, name)}
		}
		s.cache.keep(wanted, entry, writes)
	}
	if entry.missing != nil {
		return queuetopic.Topic{}, entry.missing
	}
	return entry.topic, nil
}

// List returns one page of the topics of a tenant (catalogPage).
func (s *TopicStore) List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	topics, next, err := catalogPage(ctx, s.db, topicKeyPrefix, tenantIDs(tenantID), limit, cursor, decodeTopic)
	return queuetopic.Page{Topics: topics, NextCursor: next}, err
}

// Delete removes a topic catalog entry idempotently. Followers are rejected
// even when the key is already absent so they never acknowledge local writes. A
// topic that has subscriptions is kept.
func (s *TopicStore) Delete(ctx context.Context, tenantID, name string) error {
	publishing := s.publishing.of(tenantID, name)
	publishing.Lock()
	defer publishing.Unlock()
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	if err := s.checkWrite(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkWrite(ctx); err != nil {
		return err
	}
	if err := s.requireNoSubscriptions(ctx, tenantID, name); err != nil {
		return err
	}
	topicID := queuetopic.PhysicalID(tenantID, name)
	// Absolute policies retain their monotonic cutoff. Removing it while rows
	// await cleanup would let a recreated catalog entry expose those rows again.
	current, exists, err := s.read(topicID)
	if err != nil {
		return err
	}
	if exists && current.Policy.AbsoluteExpiry {
		if err := s.requireEmptyAbsoluteCustody(ctx, current); err != nil {
			return err
		}
	}
	audit.FromContext(ctx).Versions(current.Version, 0)
	err = s.db.DeleteAudited(ctx, topicKey(topicID))
	s.cache.forget(topicName{tenant: tenantID, name: name})
	if err != nil {
		return fmt.Errorf("delete queue topic %q: %w", topicID, err)
	}
	return nil
}

func (s *TopicStore) requireEmptyAbsoluteCustody(ctx context.Context, topic queuetopic.Topic) error {
	if s.custody != nil {
		active, err := s.custody(ctx, topic.TenantID, topic.TopicName)
		if err != nil {
			return err
		}
		if active {
			return &queuetopic.ConflictError{TopicID: topic.TopicID}
		}
		return nil
	}
	inspector, ok := s.db.(interface {
		HasAbsoluteTopicCustody(context.Context, string, string) (bool, error)
	})
	if !ok {
		return &queuetopic.ConflictError{TopicID: topic.TopicID}
	}
	active, err := inspector.HasAbsoluteTopicCustody(ctx, topic.TenantID, topic.TopicName)
	if err != nil {
		return err
	}
	if active {
		return &queuetopic.ConflictError{TopicID: topic.TopicID}
	}
	return nil
}

func (s *TopicStore) read(topicID string) (queuetopic.Topic, bool, error) {
	payload, err := s.db.Get(topicKey(topicID))
	if errors.Is(err, ErrNotFound) {
		return queuetopic.Topic{}, false, nil
	}
	if err != nil {
		return queuetopic.Topic{}, false, fmt.Errorf("read queue topic %q: %w", topicID, err)
	}
	topic, err := decodeTopic(topicID, payload)
	return topic, err == nil, err
}

// decodeTopic decodes the record that is stored for a topic.
func decodeTopic(topicID string, record []byte) (queuetopic.Topic, error) {
	var topic queuetopic.Topic
	if err := json.Unmarshal(record, &topic); err != nil {
		return queuetopic.Topic{}, fmt.Errorf("decode queue topic %q: %w", topicID, err)
	}
	if topic.TopicID != topicID || queuetopic.PhysicalID(topic.TenantID, topic.TopicName) != topicID {
		return queuetopic.Topic{}, fmt.Errorf("decode queue topic %q: stored identity does not match key", topicID)
	}
	return topic, nil
}

func topicKey(topicID string) []byte {
	return []byte(topicKeyPrefix + topicID)
}

// checkWrite is the leader gate in front of every read-modify-write of the
// catalog.
func (s *TopicStore) checkWrite(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.db.RequireCurrentLeader(ctx)
}

func validateDesired(topic queuetopic.Topic) error {
	if err := queuetopic.ValidateIdentity(topic.TenantID, topic.TopicName); err != nil {
		return err
	}
	if topic.TopicID != queuetopic.PhysicalID(topic.TenantID, topic.TopicName) {
		return errors.New("queue topic identity does not match physical id")
	}
	return nil
}
