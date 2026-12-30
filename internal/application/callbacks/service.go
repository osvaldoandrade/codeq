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
	store Store
}

// NewService builds the service.
func NewService(store Store) *Service {
	return &Service{store: store}
}

// List returns up to limit callbacks of a tenant that are in state. A limit of 0
// stands for DefaultListLimit. cursor is the one of the page before.
func (s *Service) List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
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
	return s.store.Redeliver(ctx, tenantID, eventID)
}
