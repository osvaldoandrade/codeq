// Package audit writes the trail of administrative actions and reads it back.
package audit

import (
	"context"
	"log/slog"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Store keeps the records.
type Store interface {
	// Append writes the record of an action that no batch carried. The record
	// of an action that was announced replaces the one that is there.
	Append(record audit.Record) error
	// List returns one page. A cursor that no page gave fails with
	// domain.ErrInvalidCursor.
	List(ctx context.Context, query audit.Query) (audit.Page, error)
}

// Trail opens an entry for every administrative action, writes what became of
// it and lists what was written.
type Trail struct {
	store  Store
	kept   func() bool
	now    func() time.Time
	logger *slog.Logger
}

// NewTrail builds the trail over store. kept says whether every member of the
// cluster knows audit records; it is asked for each action, and while it says
// no the actions are only logged.
func NewTrail(store Store, kept func() bool, now func() time.Time, logger *slog.Logger) *Trail {
	return &Trail{store: store, kept: kept, now: now, logger: logger}
}

// NewUnavailable returns a trail without a store: it logs the actions, and its
// listing fails with reason.
func NewUnavailable(reason string) *Trail {
	return NewTrail(unavailable{reason: reason}, func() bool { return false }, time.Now, slog.Default())
}

type unavailable struct{ reason string }

// Append fails: there is no store.
func (u unavailable) Append(audit.Record) error {
	return domain.ErrFeatureUnavailable.Withf("audit trail unavailable: %s", u.reason)
}

// List fails: there is no store.
func (u unavailable) List(context.Context, audit.Query) (audit.Page, error) {
	return audit.Page{}, u.Append(audit.Record{})
}

// Open starts the entry of an action that is about to run.
func (t *Trail) Open(subject audit.Subject) *audit.Entry {
	return audit.Open(subject, t.kept(), t.now)
}

// Announce writes the record of the action that ctx belongs to before the action
// takes effect (audit.Entry.Announce). When it fails, the action must not go on.
func (t *Trail) Announce(ctx context.Context) error {
	return audit.FromContext(ctx).Announce(t.store.Append)
}

// Finish writes what became of an action, now that its request was answered. A
// record that cannot be stored never changes that answer, because the action is
// done: the failure is counted, and the log keeps the record.
func (t *Trail) Finish(ctx context.Context, entry *audit.Entry, answer audit.Answer) {
	record, verdict := entry.Close(answer)
	if verdict == audit.Silent {
		return
	}
	if verdict == audit.Owed {
		if err := t.store.Append(record); err != nil {
			metrics.AuditWriteFailures.Inc()
			t.log(ctx, slog.LevelError, "administrative action left no audit record", record, "error", err)
			return
		}
	}
	t.log(ctx, slog.LevelInfo, "administrative action", record)
}

func (t *Trail) log(ctx context.Context, level slog.Level, message string, r audit.Record, extra ...any) {
	fields := []any{
		"event", "codeq_audit", "id", r.ID, "at", r.At, "tenantId", r.TenantID, "actor", r.Actor,
		"action", string(r.Action), "target", r.Target, "requestId", r.RequestID, "outcome", string(r.Outcome),
	}
	if r.Code != "" {
		fields = append(fields, "code", r.Code)
	}
	if r.VersionBefore != 0 {
		fields = append(fields, "versionBefore", r.VersionBefore)
	}
	if r.VersionAfter != 0 {
		fields = append(fields, "versionAfter", r.VersionAfter)
	}
	if len(r.Detail) > 0 {
		fields = append(fields, "detail", r.Detail)
	}
	t.logger.Log(ctx, level, message, append(fields, extra...)...)
}

// List returns one page of the trail, the newest record first.
func (t *Trail) List(ctx context.Context, query audit.Query) (audit.Page, error) {
	switch {
	case query.Limit == 0:
		query.Limit = audit.DefaultPageSize
	case query.Limit < 0 || query.Limit > audit.MaxPageSize:
		return audit.Page{}, domain.ErrInvalidListLimit
	}
	return t.store.List(ctx, query)
}
