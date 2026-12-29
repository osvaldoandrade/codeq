package callbacks

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// DefaultListLimit is the page size of a listing that names none.
	DefaultListLimit = 100
	// MaxListLimit is the largest page size, as for a listing of tasks.
	MaxListLimit = 500
)

// Store holds the callbacks of all shards. The outboxes of the store have the
// details.
type Store interface {
	List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error)
	Redeliver(ctx context.Context, tenantID, eventID string) error
}

// Service shows an administrator the callbacks of a tenant that have not arrived,
// and has one of them delivered again.
type Service struct {
	store     Store
	available func() error
}

// NewService builds the service. available returns an error while the cluster does
// not store callbacks. It is asked on every call, because the answer changes while
// a cluster is upgraded.
func NewService(store Store, available func() error) *Service {
	return &Service{store: store, available: available}
}

// Available returns nil when the service can be used, and otherwise the error that
// every operation returns.
func (s *Service) Available() error { return s.available() }

// List returns up to limit callbacks of a tenant that are in state. A limit of 0
// stands for DefaultListLimit. cursor is the one of the page before.
func (s *Service) List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	if err := s.Available(); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = DefaultListLimit
	}
	if limit < 1 || limit > MaxListLimit {
		return nil, domain.ErrInvalidListLimit
	}
	return s.store.List(ctx, tenantID, state, limit, cursor)
}

// Redeliver starts a new round of attempts for a callback that was given up. One
// that is pending goes on as it was.
func (s *Service) Redeliver(ctx context.Context, tenantID, eventID string) error {
	if err := s.Available(); err != nil {
		return err
	}
	return s.store.Redeliver(ctx, tenantID, eventID)
}
