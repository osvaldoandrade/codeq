package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"sync"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// subscriptionKeyPrefix starts the key of a subscription of a topic (ADR 0025):
//
//	codeq/admin/topic-subscriptions/<tenant>.<topic>:<name> → JSON queuetopic.Subscription
//
// It is the ID a topic with the name of the subscription's queue would have, and
// it stands apart from the topics, because a release without subscriptions reads
// everything below their prefix as a topic.
const subscriptionKeyPrefix = "codeq/admin/topic-subscriptions/"

var (
	subscriptionKeysStart = []byte(subscriptionKeyPrefix)
	subscriptionKeysEnd   = prefixUpper(subscriptionKeysStart)
)

func subscriptionKey(tenantID, topic, name string) []byte {
	return []byte(subscriptionKeyPrefix + subscriptionID(tenantID, topic, name))
}

// subscriptionID is the id of a subscription in its catalog. Without a name it is what
// the ids of all subscriptions of the topic begin with, and those of no other: a topic
// with subscriptions has a label as its name, and so has a subscription, and no label
// has a ':' in it.
func subscriptionID(tenantID, topic, name string) string {
	return queuetopic.PhysicalID(tenantID, string(queuetopic.SubscriptionCommand(topic, name)))
}

// topicLocks keep the subscriptions of a topic as they are while a message is
// published to it. A publish holds the lock of the topic for reading, from the
// moment it looks which subscriptions there are to its last commit, and whoever
// changes them, or deletes the topic, holds it for writing. So a subscription is
// never deleted while a copy for it is on its way, and one that is stored gets
// every message whose publish begins afterwards.
//
// Topics share locks, so a change of one topic can wait for a publish to
// another. The lock comes before every other lock of the catalog and of the
// tasks.
type topicLocks struct {
	stripes [256]sync.RWMutex
}

var topicLockSeed = maphash.MakeSeed()

func (l *topicLocks) of(tenantID, topic string) *sync.RWMutex {
	return &l.stripes[maphash.Comparable(topicLockSeed, topicName{tenant: tenantID, name: topic})%uint64(len(l.stripes))]
}

// UpsertSubscription creates or updates a subscription, or confirms one that
// asks for the same, and reports whether it is new. The topic has to exist.
func (s *TopicStore) UpsertSubscription(ctx context.Context, desired queuetopic.Subscription) (queuetopic.Subscription, bool, error) {
	if err := queuetopic.ValidateSubscriptionIdentity(desired.TenantID, desired.TopicName, desired.Name); err != nil {
		return queuetopic.Subscription{}, false, err
	}
	unlock, err := s.lockTopic(ctx, desired.TenantID, desired.TopicName)
	if err != nil {
		return queuetopic.Subscription{}, false, err
	}
	defer unlock()
	current, exists, err := s.replacedSubscription(ctx, desired)
	if err != nil {
		return queuetopic.Subscription{}, false, err
	}
	entry := audit.FromContext(ctx)
	if exists && queuetopic.SameSubscription(current, desired) {
		entry.Versions(current.Version, current.Version)
		return current, false, nil
	}
	desired.Version = 1
	if exists {
		desired.CreatedAt = current.CreatedAt
		desired.Version = current.Version + 1
	}
	body, err := json.Marshal(desired)
	if err != nil {
		return queuetopic.Subscription{}, false, fmt.Errorf("marshal the subscription %q: %w", desired.Command, err)
	}
	entry.Versions(current.Version, desired.Version)
	err = s.db.SetAudited(ctx, subscriptionKey(desired.TenantID, desired.TopicName, desired.Name), body)
	s.cache.forget(topicName{tenant: desired.TenantID, name: string(desired.Command)})
	if err != nil {
		return queuetopic.Subscription{}, false, fmt.Errorf("persist the subscription %q: %w", desired.Command, err)
	}
	return desired, !exists, nil
}

// replacedSubscription reads the subscription that desired replaces. If there is
// none, desired is a new one: its topic has to be one that can have it, and may
// not have as many as it can.
func (s *TopicStore) replacedSubscription(ctx context.Context, desired queuetopic.Subscription) (queuetopic.Subscription, bool, error) {
	none := queuetopic.Subscription{}
	topicID := queuetopic.PhysicalID(desired.TenantID, desired.TopicName)
	topic, exists, err := s.read(topicID)
	if err != nil {
		return none, false, err
	}
	if !exists {
		return none, false, &queuetopic.NotFoundError{TopicID: topicID}
	}
	if err := topic.CheckSubscribable(); err != nil {
		return none, false, err
	}
	current, exists, err := s.readSubscription(desired.TenantID, desired.TopicName, desired.Name)
	if err != nil || exists {
		return current, exists, err
	}
	others, err := s.readSubscriptions(ctx, desired.TenantID, desired.TopicName)
	if err != nil {
		return none, false, err
	}
	return none, false, countRefusal(quotaSubscriptions, s.declared.Subscription(int64(len(others))))
}

// GetSubscription returns one subscription, or a SubscriptionNotFoundError.
func (s *TopicStore) GetSubscription(ctx context.Context, tenantID, topic, name string) (queuetopic.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return queuetopic.Subscription{}, err
	}
	sub, exists, err := s.readSubscription(tenantID, topic, name)
	if err == nil && !exists {
		err = &queuetopic.SubscriptionNotFoundError{TopicID: queuetopic.PhysicalID(tenantID, topic), Name: name}
	}
	return sub, err
}

// Subscriptions returns one page of the subscriptions of a topic (catalogPage), or a
// NotFoundError when there is no such topic.
func (s *TopicStore) Subscriptions(ctx context.Context, tenantID, topic string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	subs, next, err := s.subscriptions(ctx, tenantID, topic, limit, cursor)
	if err == nil && len(subs) == 0 { // a topic that has some is there: it is not deleted before them
		_, err = s.topic(ctx, tenantID, topic)
	}
	if err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	return queuetopic.SubscriptionPage{Subscriptions: subs, NextCursor: next}, nil
}

// topic is Get for a caller that wants a topic to publish or to subscribe to, and
// not what governs a queue. The queue of a subscription has a policy, but it is
// no topic. A topic whose name is no label is one, but only as the policy of its
// queue, and for this caller it is not there: the error says why.
func (s *TopicStore) topic(ctx context.Context, tenantID, name string) (queuetopic.Topic, error) {
	if _, _, isSubscription := queuetopic.SplitSubscription(name); isSubscription {
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: queuetopic.PhysicalID(tenantID, name)}
	}
	topic, err := s.Get(ctx, tenantID, name)
	if err != nil {
		return queuetopic.Topic{}, err
	}
	if !queuetopic.TakesMessages(name) {
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: topic.TopicID, QueueOnly: true}
	}
	return topic, nil
}

// published reads what a publish to a topic depends on, the topic and its
// subscriptions, or returns a NotFoundError. The caller holds the lock of the
// topic for reading and has passed the leader gate of the catalog: only the leader
// knows the subscriptions as they are.
func (s *TopicStore) published(ctx context.Context, tenantID, topic string) (queuetopic.Topic, []queuetopic.Subscription, error) {
	stored, err := s.topic(ctx, tenantID, topic)
	if err != nil {
		return queuetopic.Topic{}, nil, err
	}
	subs, err := s.readSubscriptions(ctx, tenantID, topic)
	return stored, subs, err
}

// DeleteSubscription removes a subscription, and does nothing when there is
// none. Before it does it calls vacate, which looks whether the queue of the
// subscription may go: an error of vacate keeps the subscription. No message
// reaches the queue from the moment vacate is called.
//
// The tasks of a queue are spread over the shards, and only the leader of a shard
// knows all that it holds. So this node has to lead every one of them.
func (s *TopicStore) DeleteSubscription(ctx context.Context, tenantID, topic, name string, vacate func(context.Context) error) error {
	if _, err := s.readEveryShard(ctx); err != nil {
		return err
	}
	unlock, err := s.lockTopic(ctx, tenantID, topic)
	if err != nil {
		return err
	}
	defer unlock()
	current, exists, err := s.readSubscription(tenantID, topic, name)
	if err != nil || !exists {
		return err
	}
	reads, err := s.readEveryShard(ctx)
	if err != nil {
		return err
	}
	if err := vacate(ctx); err != nil {
		return err
	}
	if err := reads.confirm(ctx, s.db); err != nil {
		return err
	}
	command := queuetopic.SubscriptionCommand(topic, name)
	audit.FromContext(ctx).Versions(current.Version, 0)
	err = s.db.DeleteAudited(ctx, subscriptionKey(tenantID, topic, name))
	s.cache.forget(topicName{tenant: tenantID, name: string(command)})
	if err != nil {
		return fmt.Errorf("delete the subscription %q: %w", command, err)
	}
	return nil
}

// lockTopic passes the leader gate, keeps the publishes to a topic out and
// passes the gate again: the leadership may have changed while it waited.
func (s *TopicStore) lockTopic(ctx context.Context, tenantID, topic string) (func(), error) {
	if err := s.checkWrite(ctx); err != nil {
		return nil, err
	}
	lock := s.publishing.of(tenantID, topic)
	lock.Lock()
	if err := s.checkWrite(ctx); err != nil {
		lock.Unlock()
		return nil, err
	}
	return lock.Unlock, nil
}

// readEveryShard passes the leader gate of all shards, which are read from then on.
func (s *TopicStore) readEveryShard(ctx context.Context) (shardReads, error) {
	var reads shardReads
	for _, shard := range s.shards {
		if err := reads.begin(ctx, shard); err != nil {
			return nil, err
		}
	}
	return reads, nil
}

// requireNoSubscriptions refuses a change of a topic that subscriptions do not
// survive. The caller holds the lock of the topic, so none is added meanwhile.
func (s *TopicStore) requireNoSubscriptions(ctx context.Context, tenantID, topic string) error {
	subs, err := s.readSubscriptions(ctx, tenantID, topic)
	if err == nil && len(subs) > 0 {
		err = &queuetopic.SubscribedError{TopicID: queuetopic.PhysicalID(tenantID, topic)}
	}
	return err
}

func (s *TopicStore) readSubscription(tenantID, topic, name string) (queuetopic.Subscription, bool, error) {
	id := subscriptionID(tenantID, topic, name)
	body, err := s.db.Get(subscriptionKey(tenantID, topic, name))
	if errors.Is(err, ErrNotFound) {
		return queuetopic.Subscription{}, false, nil
	}
	if err != nil {
		return queuetopic.Subscription{}, false, fmt.Errorf("read the subscription %q: %w", id, err)
	}
	sub, err := decodeSubscription(id, body)
	return sub, err == nil, err
}

// readSubscriptions returns every subscription of a topic, in the order of their
// names. limits.maxSubscriptionsPerTopic bounds how many there are.
func (s *TopicStore) readSubscriptions(ctx context.Context, tenantID, topic string) ([]queuetopic.Subscription, error) {
	subs, _, err := s.subscriptions(ctx, tenantID, topic, math.MaxInt, "")
	return subs, err
}

func (s *TopicStore) subscriptions(ctx context.Context, tenantID, topic string, limit int, cursor string) (subs []queuetopic.Subscription, next string, err error) {
	return catalogPage(ctx, s.db, subscriptionKeyPrefix, subscriptionID(tenantID, topic, ""), limit, cursor, decodeSubscription)
}

// decodeSubscription decodes the record that is stored for the subscription with id.
func decodeSubscription(id string, record []byte) (queuetopic.Subscription, error) {
	var sub queuetopic.Subscription
	if err := json.Unmarshal(record, &sub); err != nil {
		return queuetopic.Subscription{}, fmt.Errorf("decode the subscription %q: %w", id, err)
	}
	if sub.Command != queuetopic.SubscriptionCommand(sub.TopicName, sub.Name) || subscriptionID(sub.TenantID, sub.TopicName, sub.Name) != id {
		return queuetopic.Subscription{}, fmt.Errorf("decode the subscription %q: stored identity does not match key", id)
	}
	return sub, nil
}

// readGoverned reads what governs the queue with the name, as a topic of that
// name: a subscription when the name is the one of a subscription's queue, and a
// topic otherwise.
func (s *TopicStore) readGoverned(tenantID, name string) (queuetopic.Topic, bool, error) {
	topic, subscription, isSubscription := queuetopic.SplitSubscription(name)
	if !isSubscription {
		return s.read(queuetopic.PhysicalID(tenantID, name))
	}
	sub, exists, err := s.readSubscription(tenantID, topic, subscription)
	if err != nil || !exists {
		return queuetopic.Topic{}, false, err
	}
	return sub.Queue(), true, nil
}
