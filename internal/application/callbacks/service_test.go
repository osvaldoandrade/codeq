package callbacks

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// askedStore remembers what it was asked for and answers with err.
type askedStore struct {
	asked string
	limit int
	err   error
}

func (s *askedStore) List(_ context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	s.asked, s.limit = strings.Join([]string{"list", tenantID, string(state), cursor}, " "), limit
	return &callback.Page{NextCursor: "next"}, s.err
}

func (s *askedStore) Redeliver(_ context.Context, tenantID, eventID string) error {
	s.asked = strings.Join([]string{"redeliver", tenantID, eventID}, " ")
	return s.err
}

func TestServiceListsCallbacks(t *testing.T) {
	t.Parallel()
	for limit, want := range map[int]int{0: DefaultListLimit, 1: 1, MaxListLimit: MaxListLimit, -1: 0, MaxListLimit + 1: 0} {
		store := &askedStore{}
		service := NewService(store, func() error { return nil })
		page, err := service.List(context.Background(), "acme", callback.StateFailed, limit, "cursor")
		if want == 0 {
			if !errors.Is(err, domain.ErrInvalidListLimit) || store.asked != "" {
				t.Errorf("a page of %d: %v, and the store was asked for %q", limit, err, store.asked)
			}
			continue
		}
		if err != nil || page.NextCursor != "next" || store.asked != "list acme failed cursor" || store.limit != want {
			t.Errorf("a page of %d: %+v, %v; the store was asked for %q, %d of them", limit, page, err, store.asked, store.limit)
		}
	}
}

func TestServiceRedelivers(t *testing.T) {
	t.Parallel()
	for _, answer := range []error{nil, domain.ErrNotFound} {
		store := &askedStore{err: answer}
		service := NewService(store, func() error { return nil })
		if err := service.Redeliver(context.Background(), "acme", "evt-1"); !errors.Is(err, answer) || store.asked != "redeliver acme evt-1" {
			t.Errorf("redeliver: %v, want %v, and the store was asked for %q", err, answer, store.asked)
		}
	}
}

// TestServiceWaitsForTheCluster: while the cluster does not store callbacks the
// store is not even asked.
func TestServiceWaitsForTheCluster(t *testing.T) {
	t.Parallel()
	store := &askedStore{}
	service := NewService(store, func() error { return domain.ErrFeatureUnavailable })
	_, listed := service.List(context.Background(), "acme", callback.StatePending, 0, "")
	for name, err := range map[string]error{
		"available": service.Available(), "list": listed, "redeliver": service.Redeliver(context.Background(), "acme", "evt-1"),
	} {
		if !errors.Is(err, domain.ErrFeatureUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if store.asked != "" {
		t.Errorf("the store was asked for %q", store.asked)
	}
}
