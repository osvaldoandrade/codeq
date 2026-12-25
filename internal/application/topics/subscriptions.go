package topics

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// purgeStep bounds how many tasks of one state the deletion of a
	// subscription removes at a time. The publishes to the topic wait that long.
	purgeStep = 256
	// purgePause is the time between two steps, in which those publishes run and
	// a task that a claim has in hand is delivered or given back.
	purgePause = 5 * time.Millisecond
	// purgeTime bounds the whole deletion. It is half of the time a follower
	// waits for the answer of the leader (leaderforward.DefaultTimeout).
	purgeTime = 5 * time.Second
)

// waitingStates are the states of the tasks that wait in a queue, in the order in
// which a task can go through them. Whoever looks at them in this order meets
// every task that waits all along, also one that becomes ready meanwhile.
var waitingStates = []domain.QueueState{domain.QueueStateDelayed, domain.QueueStateReady, domain.QueueStateDLQ}

// SubscriptionStore is the consumer-owned persistence boundary for the
// subscriptions of topics.
type SubscriptionStore interface {
	UpsertSubscription(ctx context.Context, desired queuetopic.Subscription) (stored queuetopic.Subscription, created bool, err error)
	GetSubscription(ctx context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error)
	// Subscriptions returns one page of the subscriptions of a topic, in the order
	// of their names. A cursor that no page of this topic returned fails with
	// domain.ErrInvalidCursor.
	Subscriptions(ctx context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error)
	// DeleteSubscription calls vacate before it deletes a subscription, and
	// keeps it when vacate fails. No message is published to the topic from the
	// call of vacate on. Without such a subscription it does nothing.
	DeleteSubscription(ctx context.Context, tenantID, topicName, name string, vacate func(context.Context) error) error
}

// Queues is what the service needs of the tasks of a subscription.
type Queues interface {
	// PurgeQueue deletes up to limit tasks that wait in one state of a queue and
	// says whether more of them wait. With the limit 0 it only says that.
	PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error)
}

// Subscriptions implements the administration of the subscriptions of topics
// (ADR 0025).
type Subscriptions struct {
	store     SubscriptionStore
	queues    Queues
	available func() error
	logger    *slog.Logger
	now       func() time.Time
}

// NewSubscriptions builds the service. available returns an error while some node
// of the cluster may not know what a subscription is. It is asked on every call,
// because the answer changes while a cluster is upgraded.
func NewSubscriptions(store SubscriptionStore, queues Queues, available func() error, logger *slog.Logger, now func() time.Time) *Subscriptions {
	return &Subscriptions{store: store, queues: queues, available: available, logger: logger, now: now}
}

// Available returns nil when the service can be used, and otherwise the error
// that every operation returns.
func (s *Subscriptions) Available() error { return s.available() }

// Upsert creates or reconciles a subscription idempotently and reports whether it
// is new. It gets the messages that are published from now on.
func (s *Subscriptions) Upsert(ctx context.Context, tenantID, topicName, name string, policy queuetopic.Policy, filter *queuetopic.Filter) (queuetopic.Subscription, bool, error) {
	if err := s.available(); err != nil {
		return queuetopic.Subscription{}, false, err
	}
	desired, err := queuetopic.NewSubscription(tenantID, topicName, name, policy, filter, s.now())
	if err != nil {
		return queuetopic.Subscription{}, false, err
	}
	return s.store.UpsertSubscription(ctx, desired)
}

// Get returns one subscription.
func (s *Subscriptions) Get(ctx context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	if err := s.check(tenantID, topicName, name); err != nil {
		return queuetopic.Subscription{}, err
	}
	return s.store.GetSubscription(ctx, tenantID, topicName, name)
}

// List returns one page of the subscriptions of a topic, in the order of their names.
// The limit is 0 for a page of the default size.
func (s *Subscriptions) List(ctx context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	if err := s.available(); err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	if err := queuetopic.ValidateIdentity(tenantID, topicName); err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	size, err := paging.Size(limit)
	if err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	return s.store.Subscriptions(ctx, tenantID, topicName, size, cursor)
}

// Delete removes a subscription. While tasks wait in its queue, ready, delayed or
// dead-lettered, it fails with a queuetopic.SubscriptionInUseError. With purge it
// deletes these tasks first, and fails so only when there are more than it can
// delete in the time it has. by is who asks for it.
//
// A task that a worker holds does not keep the subscription. The worker can finish
// it, and when it does not, the task goes back to the queue, where the defaults of
// the server apply to it from then on.
//
// To delete a subscription that does not exist changes nothing.
func (s *Subscriptions) Delete(ctx context.Context, tenantID, topicName, name, by string, purge bool) error {
	if err := s.check(tenantID, topicName, name); err != nil {
		return err
	}
	d := &deletion{Subscriptions: s, tenantID: tenantID, topicName: topicName, name: name}
	if purge {
		d.step = purgeStep
	}
	err := d.run(ctx)
	switch {
	case d.purged > 0 || d.vacated:
		s.logger.InfoContext(ctx, "subscription deleted", "event", "codeq_subscription_deleted",
			"command", string(d.command()), "tenant", tenantID, "by", by, "purged", d.purged, "complete", err == nil)
	case err == nil: // there was none
		audit.FromContext(ctx).Unchanged()
	}
	return err
}

// deletion is one call of Delete.
type deletion struct {
	*Subscriptions
	tenantID, topicName, name string
	// step is how many tasks of one state it may delete at a time. It is 0 when
	// it may not delete any.
	step int
	// purged is how many tasks it has deleted, and vacated says that it found the
	// queue empty.
	purged  int
	vacated bool
}

func (d *deletion) command() domain.Command {
	return queuetopic.SubscriptionCommand(d.topicName, d.name)
}

// run deletes the subscription, and before it step by step the tasks that wait.
func (d *deletion) run(ctx context.Context) error {
	for start := d.now(); ; {
		err := d.store.DeleteSubscription(ctx, d.tenantID, d.topicName, d.name, d.vacate)
		var inUse *queuetopic.SubscriptionInUseError
		if d.step == 0 || !errors.As(err, &inUse) || d.now().Sub(start) >= purgeTime {
			return err
		}
		if err := pause(ctx, purgePause); err != nil {
			return err
		}
	}
}

// vacate deletes a step of the tasks that wait in the queue, and fails with a
// SubscriptionInUseError when more of them wait.
func (d *deletion) vacate(ctx context.Context) error {
	remaining := false
	for _, state := range waitingStates {
		out, err := d.queues.PurgeQueue(ctx, d.command(), d.tenantID, state, d.step)
		if err != nil {
			return err
		}
		d.purged += out.Purged
		remaining = remaining || out.Remaining
	}
	if remaining {
		return &queuetopic.SubscriptionInUseError{TopicID: queuetopic.PhysicalID(d.tenantID, d.topicName), Name: d.name, Purging: d.step > 0}
	}
	d.vacated = true
	return nil
}

func (s *Subscriptions) check(tenantID, topicName, name string) error {
	if err := s.available(); err != nil {
		return err
	}
	return queuetopic.ValidateSubscriptionIdentity(tenantID, topicName, name)
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
