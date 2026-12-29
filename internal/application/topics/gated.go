package topics

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// gatedStore is a store the cluster may not be ready for yet.
type gatedStore struct {
	store     Store
	available func() error
}

// NewGatedStore returns store behind a check that runs on every call. While
// available returns an error every call fails with an UnavailableError that
// gives it as the reason, and store is not touched. The server uses it to
// keep the catalog closed until every member of the cluster can apply it.
func NewGatedStore(store Store, available func() error) Store {
	return &gatedStore{store: store, available: available}
}

func (s *gatedStore) check() error {
	if err := s.available(); err != nil {
		return &queuetopic.UnavailableError{Reason: err.Error()}
	}
	return nil
}

// Upsert writes a topic once the catalog is available.
func (s *gatedStore) Upsert(ctx context.Context, topic queuetopic.Topic) (queuetopic.Topic, bool, bool, error) {
	if err := s.check(); err != nil {
		return queuetopic.Topic{}, false, false, err
	}
	return s.store.Upsert(ctx, topic)
}

// Get reads a topic once the catalog is available.
func (s *gatedStore) Get(ctx context.Context, tenantID, topicName string) (queuetopic.Topic, error) {
	if err := s.check(); err != nil {
		return queuetopic.Topic{}, err
	}
	return s.store.Get(ctx, tenantID, topicName)
}

// List reads a page of topics once the catalog is available.
func (s *gatedStore) List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	if err := s.check(); err != nil {
		return queuetopic.Page{}, err
	}
	return s.store.List(ctx, tenantID, limit, cursor)
}

// Delete removes a topic once the catalog is available.
func (s *gatedStore) Delete(ctx context.Context, tenantID, topicName string) error {
	if err := s.check(); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, topicName)
}
