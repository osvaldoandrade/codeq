package audit

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// writeFailures reads codeq_audit_write_failures_total.
func writeFailures(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "codeq_audit_write_failures_total" {
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatal("codeq_audit_write_failures_total is not registered")
	return 0
}

var testSubject = audit.Subject{TenantID: "acme", Actor: "ops@acme", Action: audit.TopicUpsert, Target: "billing", RequestID: "req-1"}

type fakeStore struct {
	appended []audit.Record
	query    audit.Query
	err      error
}

func (f *fakeStore) Append(r audit.Record) error {
	f.appended = append(f.appended, r)
	return f.err
}

func (f *fakeStore) List(_ context.Context, query audit.Query) (audit.Page, error) {
	f.query = query
	return audit.Page{Records: f.appended}, f.err
}

// newTestTrail returns a trail over store and the lines of its log.
func newTestTrail(store Store, kept bool) (*Trail, func(t *testing.T) []map[string]any) {
	var log strings.Builder
	trail := NewTrail(store, func() bool { return kept }, time.Now, slog.New(slog.NewJSONHandler(&log, nil)))
	return trail, func(t *testing.T) []map[string]any {
		t.Helper()
		var lines []map[string]any
		for line := range strings.Lines(log.String()) {
			var fields map[string]any
			if err := json.Unmarshal([]byte(line), &fields); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			lines = append(lines, fields)
		}
		return lines
	}
}

func TestARecordIsWrittenAndLogged(t *testing.T) {
	store := &fakeStore{}
	trail, log := newTestTrail(store, true)
	entry := trail.Open(testSubject)
	entry.Versions(3, 4)
	entry.Text("note", "nightly")
	trail.Finish(t.Context(), entry, audit.Answer{})
	if len(store.appended) != 1 {
		t.Fatalf("%d records were written, want 1", len(store.appended))
	}
	record := store.appended[0]
	lines := log(t)
	if len(lines) != 1 {
		t.Fatalf("%d lines in the log, want 1: %v", len(lines), lines)
	}
	detail, _ := lines[0]["detail"].(map[string]any)
	for field, want := range map[string]any{
		"level": "INFO", "event": "codeq_audit", "id": record.ID, "at": record.At.Format(time.RFC3339Nano),
		"tenantId": "acme", "actor": "ops@acme", "action": "topic.upsert", "target": "billing", "requestId": "req-1",
		"outcome": "succeeded", "versionBefore": 3.0, "versionAfter": 4.0,
	} {
		if lines[0][field] != want {
			t.Errorf("log field %s = %v, want %v", field, lines[0][field], want)
		}
	}
	if detail["note"] != "nightly" {
		t.Errorf("log field detail = %v", lines[0]["detail"])
	}
}

// What the batch of the action already holds is not written a second time, and
// neither is anything while a member of the cluster does not know the records.
func TestASettledRecordIsOnlyLogged(t *testing.T) {
	for name, kept := range map[string]bool{"in the batch of the action": true, "below the cluster version": false} {
		store := &fakeStore{}
		trail, log := newTestTrail(store, kept)
		entry := trail.Open(testSubject)
		entry.Stage(func(audit.Record) error { return nil })
		trail.Finish(t.Context(), entry, audit.Answer{})
		if len(store.appended) != 0 || len(log(t)) != 1 {
			t.Errorf("%s: %d records were written and %d lines logged, want 0 and 1", name, len(store.appended), len(log(t)))
		}
	}
}

// What an action hands out cannot be taken back, so its record comes first. The one
// that is written at the end has the same ID, and the log has only that.
func TestAnAnnouncedActionIsOnRecordBeforeItRuns(t *testing.T) {
	store := &fakeStore{}
	trail, log := newTestTrail(store, true)
	entry := trail.Open(testSubject)
	ctx := audit.NewContext(t.Context(), entry)
	if err := trail.Announce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(store.appended) != 1 || store.appended[0].Outcome != audit.Unknown || len(log(t)) != 0 {
		t.Fatalf("before the action the trail has %+v and the log %v", store.appended, log(t))
	}
	trail.Finish(ctx, entry, audit.Answer{})
	if len(store.appended) != 2 || store.appended[1].ID != store.appended[0].ID || store.appended[1].Outcome != audit.Succeeded || len(log(t)) != 1 {
		t.Fatalf("after it the trail got %+v and the log %v", store.appended, log(t))
	}

	store.err = errors.New("no quorum")
	if err := trail.Announce(audit.NewContext(t.Context(), trail.Open(testSubject))); !errors.Is(err, store.err) {
		t.Fatalf("Announce = %v, want %v", err, store.err)
	}
	if err := trail.Announce(t.Context()); err != nil {
		t.Fatalf("a request that no administrator made: %v", err)
	}
}

func TestNothingToTellLeavesNoTrace(t *testing.T) {
	store := &fakeStore{}
	trail, log := newTestTrail(store, true)
	entry := trail.Open(testSubject)
	entry.Versions(4, 4)
	trail.Finish(t.Context(), entry, audit.Answer{})
	if len(store.appended) != 0 || len(log(t)) != 0 {
		t.Fatalf("wrote %v and logged %v", store.appended, log(t))
	}
}

// The action is done when its record cannot be stored: the failure is counted,
// and the log has what the record would have said.
func TestARecordThatCannotBeStoredIsCountedAndLogged(t *testing.T) {
	store := &fakeStore{err: errors.New("no quorum")}
	trail, log := newTestTrail(store, true)
	before := writeFailures(t)
	entry := trail.Open(testSubject)
	entry.Count("deleted", 12)
	trail.Finish(t.Context(), entry, audit.Answer{Code: domain.ErrInternal.Code})
	if got := writeFailures(t) - before; got != 1 {
		t.Errorf("counted %v failures, want 1", got)
	}
	lines := log(t)
	if len(lines) != 1 {
		t.Fatalf("%d lines in the log, want 1: %v", len(lines), lines)
	}
	detail, _ := lines[0]["detail"].(map[string]any)
	if lines[0]["level"] != "ERROR" || lines[0]["error"] != "no quorum" || lines[0]["outcome"] != "partial" || lines[0]["code"] != "internal" || detail["deleted"] != 12.0 {
		t.Fatalf("log line %v does not hold the record and the reason", lines[0])
	}
}

// slowStore needs a second for each record.
type slowStore struct {
	mu sync.Mutex
	fakeStore
}

func (s *slowStore) Append(r audit.Record) error {
	time.Sleep(time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeStore.Append(r)
}

// Whoever waits for the actions under way finds their records in the store afterwards, or
// is told that one goes on.
func TestTheTrailIsSettledOnceEveryActionHasItsRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowStore{}
		trail, _ := newTestTrail(store, true)
		settled := func(within time.Duration) (after time.Duration, err error) {
			ctx, cancel := context.WithTimeout(t.Context(), within)
			defer cancel()
			began := time.Now()
			err = trail.Settled(ctx)
			return time.Since(began), err
		}
		if after, err := settled(time.Minute); after != 0 || err != nil {
			t.Errorf("before the first action: %v after %s", err, after)
		}
		for round := range 2 {
			for _, takes := range []time.Duration{2 * time.Second, 4 * time.Second} {
				entry := trail.Open(testSubject)
				time.AfterFunc(takes, func() { trail.Finish(t.Context(), entry, audit.Answer{}) })
			}
			if after, err := settled(3 * time.Second); after != 3*time.Second || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("round %d: %v after %s, and an action was under way", round, err, after)
			}
			if after, err := settled(time.Minute); after != 2*time.Second || err != nil || len(store.appended) != 2*(round+1) {
				t.Errorf("round %d: %v after %s with %d records, want none after 2s with %d", round, err, after, len(store.appended), 2*(round+1))
			}
		}
	})
}

func TestListBoundsThePage(t *testing.T) {
	store := &fakeStore{}
	trail, _ := newTestTrail(store, true)
	for limit, want := range map[int]int{0: paging.DefaultSize, 1: 1, paging.MaxSize: paging.MaxSize} {
		if _, err := trail.List(t.Context(), audit.Query{TenantID: "acme", Limit: limit}); err != nil || store.query.Limit != want || store.query.TenantID != "acme" {
			t.Errorf("limit %d: asked the store for %+v, %v; want %d", limit, store.query, err, want)
		}
	}
	for _, limit := range []int{-1, paging.MaxSize + 1} {
		if _, err := trail.List(t.Context(), audit.Query{Limit: limit}); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("limit %d: %v, want invalid_request", limit, err)
		}
	}
}

// A server that is built without a store still runs its administrative routes.
func TestTheUnavailableTrailOnlyLogs(t *testing.T) {
	trail := NewUnavailable("no store")
	before := writeFailures(t)
	trail.Finish(t.Context(), trail.Open(testSubject), audit.Answer{})
	if got := writeFailures(t) - before; got != 0 {
		t.Errorf("counted %v failures without a store, want none", got)
	}
	if _, err := trail.List(t.Context(), audit.Query{}); !errors.Is(err, domain.ErrFeatureUnavailable) || !strings.Contains(err.Error(), "no store") {
		t.Errorf("List = %v, want feature_unavailable with the reason", err)
	}
}
