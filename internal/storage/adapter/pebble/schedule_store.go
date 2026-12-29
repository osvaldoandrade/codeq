package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/ast"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

const scheduleKeyPrefix = "codeq/admin/schedules/"

// ScheduleStore keeps the recurring schedule catalog in Pebble. Writes are
// serialized on one node and, in Raft mode, rejected on followers and
// replicated as one Pebble batch, exactly like the topic catalog.
type ScheduleStore struct {
	db       database
	declared limits.Limits
	mu       sync.Mutex
}

// NewScheduleStore builds a tenant-scoped schedule catalog over Pebble.
func NewScheduleStore(db *DB) *ScheduleStore {
	return &ScheduleStore{db: db}
}

// SetLimits makes Upsert apply the quota of schedules. It must run before the
// store is used.
func (s *ScheduleStore) SetLimits(declared limits.Limits) { s.declared = declared }

// Upsert creates the schedule, confirms an identical spec, or replaces the
// spec (bumping Version). A replacement with the same timing keeps the next
// slot and the catch-up it may be in; a new timing takes the slot computed for
// the desired schedule. The last fired slot and task and the history are kept
// in both cases.
func (s *ScheduleStore) Upsert(ctx context.Context, desired schedule.Schedule) (schedule.Schedule, bool, error) {
	if err := schedule.ValidateIdentity(desired.TenantID, desired.Name); err != nil {
		return schedule.Schedule{}, false, err
	}
	if desired.ScheduleID != schedule.PhysicalID(desired.TenantID, desired.Name) {
		return schedule.Schedule{}, false, errors.New("schedule identity does not match physical id")
	}
	unlock, err := s.lockForWrite(ctx)
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	defer unlock()

	current, exists, err := s.replacedBy(desired)
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	entry := audit.FromContext(ctx)
	if exists && schedule.SameSpec(current.Spec, desired.Spec) {
		entry.Versions(current.Version, current.Version)
		return current, false, nil
	}
	desired.Version = 1
	if exists {
		desired.Version = current.Version + 1
		desired.CreatedAt = current.CreatedAt
		desired.LastRunAt, desired.LastTaskID = current.LastRunAt, current.LastTaskID
		desired.RecentRuns = current.RecentRuns
		if schedule.SameTiming(current.Spec, desired.Spec) {
			desired.NextRunAt, desired.CatchUpRuns = current.NextRunAt, current.CatchUpRuns
		}
	}
	entry.Versions(current.Version, desired.Version)
	entry.Text(audit.DetailCommand, desired.Spec.Command)
	entry.Flag(audit.DetailPaused, desired.Spec.Paused)
	audited := func(key, value []byte) error { return s.db.SetAudited(ctx, key, value) }
	if err := s.write(desired, audited); err != nil {
		return schedule.Schedule{}, false, err
	}
	return desired, !exists, nil
}

// replacedBy reads the schedule that desired replaces. If there is none, desired
// is a new schedule and has to fit into the quota of its tenant.
func (s *ScheduleStore) replacedBy(desired schedule.Schedule) (schedule.Schedule, bool, error) {
	current, exists, err := s.read(desired.ScheduleID)
	if err != nil || exists || s.declared.MaxSchedulesPerTenant <= 0 {
		return current, exists, err
	}
	n, err := countOfTenant(s.db, scheduleKeyPrefix, desired.TenantID)
	if err != nil {
		return schedule.Schedule{}, false, fmt.Errorf("count the schedules of tenant %q: %w", desired.TenantID, err)
	}
	return schedule.Schedule{}, false, countRefusal(quotaSchedules, s.declared.Schedule(n))
}

// Get returns one schedule of the tenant.
func (s *ScheduleStore) Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := ctx.Err(); err != nil {
		return schedule.Schedule{}, err
	}
	id := schedule.PhysicalID(tenantID, name)
	current, exists, err := s.read(id)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if !exists {
		return schedule.Schedule{}, &schedule.NotFoundError{ScheduleID: id}
	}
	return current, nil
}

// Current is Get for a caller that writes by what it reads: it runs on the
// leader only, behind the gate of every write.
func (s *ScheduleStore) Current(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if err := s.checkWrite(ctx); err != nil {
		return schedule.Schedule{}, err
	}
	return s.Get(ctx, tenantID, name)
}

// List returns every schedule of the tenant, ordered by name. Tenants and
// names contain no '.', so the "<tenant>." prefix matches only that tenant.
func (s *ScheduleStore) List(ctx context.Context, tenantID string) ([]schedule.Schedule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.scan([]byte(scheduleKeyPrefix+tenantID+"."), func([]byte) bool { return true })
}

// ListPage returns one page of the schedules of a tenant (catalogPage).
func (s *ScheduleStore) ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	schedules, next, err := catalogPage(ctx, s.db, scheduleKeyPrefix, tenantIDs(tenantID), limit, cursor, decodeStored)
	return schedule.Page{Schedules: schedules, NextCursor: next}, err
}

// Delete removes a schedule idempotently. Followers are rejected even when
// the key is absent so they never acknowledge a local write.
func (s *ScheduleStore) Delete(ctx context.Context, tenantID, name string) error {
	unlock, err := s.lockForWrite(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	id := schedule.PhysicalID(tenantID, name)
	// The entry is read for the audit trail alone. One that cannot be decoded
	// is deleted like any other.
	if current, _, err := s.read(id); err == nil {
		audit.FromContext(ctx).Versions(current.Version, 0)
	}
	if err := s.db.DeleteAudited(ctx, scheduleKey(id)); err != nil {
		return fmt.Errorf("delete schedule %q: %w", id, err)
	}
	return nil
}

// Due returns the unpaused schedules of every tenant whose next slot is at
// or before now, earliest first. The caller fires them, so the read decides
// writes and comes after the leader gate: a new leader first applies the
// slots its predecessor recorded, and a follower gets a not-leader error.
//
// It goes through the whole catalog every second and finds most schedules not
// due, so it reads the next slot of each and decodes only the ones that are:
// decoding their histories would cost several times as much as the rest.
func (s *ScheduleStore) Due(ctx context.Context, now time.Time) ([]schedule.Schedule, error) {
	if err := s.checkWrite(ctx); err != nil {
		return nil, err
	}
	due, err := s.scan([]byte(scheduleKeyPrefix), func(record []byte) bool { return mayBeDue(record, now) })
	if err != nil {
		return nil, err
	}
	due = slices.DeleteFunc(due, func(sc schedule.Schedule) bool { return !sc.DueAt(now) })
	sort.SliceStable(due, func(i, j int) bool { return due[i].NextRunAt.Before(due[j].NextRunAt) })
	return due, nil
}

// Advance records what became of the due slot and moves to the next one, all in
// one write, and returns the schedule after it. It is a compare-and-set on
// (version, next slot): if the spec changed, the schedule was paused or deleted,
// or somebody else already settled this slot, nothing is written and applied is
// false.
func (s *ScheduleStore) Advance(ctx context.Context, scheduleID string, step schedule.Step) (after schedule.Schedule, applied bool, err error) {
	err = s.update(ctx, scheduleID, func(current *schedule.Schedule) bool {
		after, applied = current.Apply(step)
		*current = after
		return applied
	})
	return after, applied && err == nil, err
}

// RecordRun adds a run outside the slots to the history and changes nothing
// else. The run of a schedule that was deleted meanwhile is not recorded.
func (s *ScheduleStore) RecordRun(ctx context.Context, scheduleID string, run schedule.Run) error {
	return s.update(ctx, scheduleID, func(current *schedule.Schedule) bool {
		current.Record(run)
		return true
	})
}

// update changes one stored schedule under the store mutex. It writes nothing
// when the schedule does not exist or change reports false.
func (s *ScheduleStore) update(ctx context.Context, scheduleID string, change func(*schedule.Schedule) bool) error {
	unlock, err := s.lockForWrite(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, exists, err := s.read(scheduleID)
	if err != nil || !exists || !change(&current) {
		return err
	}
	return s.write(current, s.db.Set)
}

// lockForWrite passes the leader gate, takes the store mutex and passes the
// gate again, so a node that lost leadership while waiting never writes and
// one that won it back reads the schedule again only once it is current.
func (s *ScheduleStore) lockForWrite(ctx context.Context) (func(), error) {
	if err := s.checkWrite(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.checkWrite(ctx); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return s.mu.Unlock, nil
}

func (s *ScheduleStore) checkWrite(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.db.RequireCurrentLeader(ctx)
}

// write stores sc with set. That is SetAudited when an administrator changes the
// schedule, and Set for what its runs leave in it: the audit record of a run by
// hand is about the task that it created, and must not depend on the history.
func (s *ScheduleStore) write(sc schedule.Schedule, set func(key, value []byte) error) error {
	payload, err := json.Marshal(sc)
	if err != nil {
		return fmt.Errorf("marshal schedule %q: %w", sc.ScheduleID, err)
	}
	if err := set(scheduleKey(sc.ScheduleID), payload); err != nil {
		return fmt.Errorf("persist schedule %q: %w", sc.ScheduleID, err)
	}
	return nil
}

func (s *ScheduleStore) read(id string) (schedule.Schedule, bool, error) {
	payload, err := s.db.Get(scheduleKey(id))
	if errors.Is(err, ErrNotFound) {
		return schedule.Schedule{}, false, nil
	}
	if err != nil {
		return schedule.Schedule{}, false, fmt.Errorf("read schedule %q: %w", id, err)
	}
	sc, err := decodeStored(id, payload)
	return sc, err == nil, err
}

// decodeStored decodes the record that is stored for the schedule with id.
func decodeStored(id string, record []byte) (schedule.Schedule, error) {
	sc, err := decodeSchedule(record)
	if err != nil {
		return schedule.Schedule{}, fmt.Errorf("decode schedule %q: %w", id, err)
	}
	if sc.ScheduleID != id {
		return schedule.Schedule{}, fmt.Errorf("decode schedule %q: stored identity does not match key", id)
	}
	return sc, nil
}

// scan decodes the schedules under prefix whose stored record is wanted.
func (s *ScheduleStore) scan(prefix []byte, wanted func(record []byte) bool) ([]schedule.Schedule, error) {
	it, err := s.db.Iter(prefix, prefixEnd(prefix))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	out := []schedule.Schedule{}
	for valid := it.First(); valid; valid = it.Next() {
		if !wanted(it.Value()) {
			continue
		}
		sc, err := decodeSchedule(it.Value())
		if err != nil {
			return nil, fmt.Errorf("decode schedule %q: %w", it.Key(), err)
		}
		out = append(out, sc)
	}
	return out, it.Error()
}

// mayBeDue looks up the next slot in a stored schedule. It is false when that
// slot has yet to come, or when there is none, as for a paused schedule. Such a
// record has no field for it, or the zero time if a release before v0.8.0 wrote
// it. A record it cannot read is for the decoder, which says what is wrong with
// it.
func mayBeDue(record []byte, now time.Time) bool {
	node, err := sonic.Get(record, "nextRunAt")
	if errors.Is(err, ast.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	text, err := node.StrictString()
	if err != nil {
		return true
	}
	next, err := time.Parse(time.RFC3339, text)
	return err != nil || !next.IsZero() && !next.After(now)
}

func decodeSchedule(payload []byte) (schedule.Schedule, error) {
	var sc schedule.Schedule
	err := json.Unmarshal(payload, &sc)
	return sc, err
}

func scheduleKey(id string) []byte {
	return []byte(scheduleKeyPrefix + id)
}

// prefixEnd is the smallest key greater than every key starting with p;
// p always ends in an ASCII byte here.
func prefixEnd(p []byte) []byte {
	end := append([]byte(nil), p...)
	end[len(end)-1]++
	return end
}
