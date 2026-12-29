// Package topics implements QueueTopic administration use cases.
package topics

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// Store is the consumer-owned persistence boundary for QueueTopic policies.
type Store interface {
	Upsert(context.Context, queuetopic.Topic) (topic queuetopic.Topic, created bool, changed bool, err error)
	Get(context.Context, string, string) (queuetopic.Topic, error)
	// List returns one page of the topics of a tenant, in the order of their
	// names. A cursor that no page of this tenant returned fails with
	// domain.ErrInvalidCursor.
	List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error)
	Delete(context.Context, string, string) error
}

// Option sets an optional collaborator of the Service.
type Option func(*Service)

// WithDispatchLimits tells the service whether the cluster applies the dispatch
// rate of a policy: applied returns nil when it does, and otherwise what it is
// waiting for. Until then a policy with such a rate, which releases before v0.7.0
// do not know, is refused with that error. Without this option it is always
// accepted.
func WithDispatchLimits(applied func() error) Option {
	return func(s *Service) { s.dispatchLimits = applied }
}

// WithConcurrencyKeys is WithDispatchLimits for what a policy says about the tasks
// of one concurrency key.
func WithConcurrencyKeys(applied func() error) Option {
	return func(s *Service) { s.concurrencyKeys = applied }
}

// WithEnforcement tells the service whether the cluster enforces policies:
// enforced returns nil when it does, and otherwise what it is waiting for. Until
// then a topic has to be one that releases before v0.7.0 accept. Without this
// option policies are enforced.
func WithEnforcement(enforced func() error) Option {
	return func(s *Service) { s.enforced = enforced }
}

// Service coordinates validation and persistence without transport concerns.
type Service struct {
	store           Store
	now             func() time.Time
	enforced        func() error
	dispatchLimits  func() error
	concurrencyKeys func() error
}

// NewService builds a topic administration service.
func NewService(store Store, now func() time.Time, opts ...Option) *Service {
	if now == nil {
		now = time.Now
	}
	available := func() error { return nil }
	s := &Service{store: store, now: now, enforced: available, dispatchLimits: available, concurrencyKeys: available}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Upsert creates or reconciles a topic policy idempotently.
func (s *Service) Upsert(ctx context.Context, tenantID, topicName string, policy queuetopic.Policy) (queuetopic.Topic, bool, bool, error) {
	desired, err := s.build(tenantID, topicName, policy)
	if err == nil {
		err = s.applied(desired.Policy.Dispatch)
	}
	if err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	return s.store.Upsert(ctx, desired)
}

// applied returns nil when the cluster applies every field that d sets, and
// otherwise what it is waiting for.
func (s *Service) applied(d queuetopic.Dispatch) error {
	if d.MaxDispatchPerSecond != 0 {
		if err := s.dispatchLimits(); err != nil {
			return err
		}
	}
	if d.MaxInFlightPerKey != 0 || d.Ordered {
		return s.concurrencyKeys()
	}
	return nil
}

func (s *Service) build(tenantID, topicName string, policy queuetopic.Policy) (queuetopic.Topic, error) {
	if pending := s.enforced(); pending != nil {
		return queuetopic.NewUnenforced(tenantID, topicName, policy, s.now(), pending)
	}
	return queuetopic.New(tenantID, topicName, policy, s.now())
}

// Get returns a tenant-scoped topic.
func (s *Service) Get(ctx context.Context, tenantID, topicName string) (queuetopic.Topic, error) {
	if err := queuetopic.ValidateIdentity(tenantID, topicName); err != nil {
		return queuetopic.Topic{}, err
	}
	return s.store.Get(ctx, tenantID, topicName)
}

// List returns one page of the topics of a tenant, in the order of their names.
// The limit is 0 for a page of the default size.
func (s *Service) List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	if err := queuetopic.ValidateTenant(tenantID); err != nil {
		return queuetopic.Page{}, err
	}
	size, err := paging.Size(limit)
	if err != nil {
		return queuetopic.Page{}, err
	}
	return s.store.List(ctx, tenantID, size, cursor)
}

// Delete removes the provider catalog entry. The HTTP boundary requires an
// explicit deletion policy before this method is called.
func (s *Service) Delete(ctx context.Context, tenantID, topicName string) error {
	if err := queuetopic.ValidateIdentity(tenantID, topicName); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, topicName)
}
