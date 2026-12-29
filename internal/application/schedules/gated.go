package schedules

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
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
		return &schedule.UnavailableError{Reason: err.Error()}
	}
	return nil
}

// Upsert writes a schedule once the catalog is available.
func (s *gatedStore) Upsert(ctx context.Context, desired schedule.Schedule) (schedule.Schedule, bool, error) {
	if err := s.check(); err != nil {
		return schedule.Schedule{}, false, err
	}
	return s.store.Upsert(ctx, desired)
}

// Get reads a schedule once the catalog is available.
func (s *gatedStore) Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := s.check(); err != nil {
		return schedule.Schedule{}, err
	}
	return s.store.Get(ctx, tenantID, name)
}

// Current reads a schedule from the leader once the catalog is available.
func (s *gatedStore) Current(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := s.check(); err != nil {
		return schedule.Schedule{}, err
	}
	return s.store.Current(ctx, tenantID, name)
}

// List reads the schedules of a tenant once the catalog is available.
func (s *gatedStore) List(ctx context.Context, tenantID string) ([]schedule.Schedule, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	return s.store.List(ctx, tenantID)
}

// ListPage reads a page of schedules once the catalog is available.
func (s *gatedStore) ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	if err := s.check(); err != nil {
		return schedule.Page{}, err
	}
	return s.store.ListPage(ctx, tenantID, limit, cursor)
}

// Delete removes a schedule once the catalog is available.
func (s *gatedStore) Delete(ctx context.Context, tenantID, name string) error {
	if err := s.check(); err != nil {
		return err
	}
	return s.store.Delete(ctx, tenantID, name)
}

// Due lists what is due once the catalog is available.
func (s *gatedStore) Due(ctx context.Context, now time.Time) ([]schedule.Schedule, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	return s.store.Due(ctx, now)
}

// Advance records what became of a slot once the catalog is available.
func (s *gatedStore) Advance(ctx context.Context, scheduleID string, step schedule.Step) (schedule.Schedule, bool, error) {
	if err := s.check(); err != nil {
		return schedule.Schedule{}, false, err
	}
	return s.store.Advance(ctx, scheduleID, step)
}

// RecordRun adds a manual run to the history once the catalog is available.
func (s *gatedStore) RecordRun(ctx context.Context, scheduleID string, run schedule.Run) error {
	if err := s.check(); err != nil {
		return err
	}
	return s.store.RecordRun(ctx, scheduleID, run)
}
