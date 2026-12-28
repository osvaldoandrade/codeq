package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// failingReplicator leads until a write reaches it, then fails that write
// with err. leadsAfter is what IsLeader answers from then on.
type failingReplicator struct {
	err        error
	leadsAfter bool
	failed     bool
}

func (r *failingReplicator) IsLeader() bool         { return !r.failed || r.leadsAfter }
func (r *failingReplicator) LeaderHTTPAddr() string { return "http://new-leader" }
func (r *failingReplicator) Replicate([]byte) error { r.failed = true; return r.err }

var replicationFailures = []struct {
	name       string
	err        error
	leadsAfter bool
	code       *domain.Error
	forwarded  bool
}{
	{"refused and the leadership moved", fmt.Errorf("replicate: %w", domain.ErrLeaderUnavailable), false, domain.ErrLeaderUnavailable, true},
	{"refused by a leader that is busy", fmt.Errorf("replicate: %w", domain.ErrLeaderUnavailable), true, domain.ErrLeaderUnavailable, false},
	{"lost while committing", fmt.Errorf("replicate: %w", domain.ErrOutcomeUnknown), false, domain.ErrOutcomeUnknown, false},
	{"unknown while still leading", fmt.Errorf("replicate: %w", domain.ErrOutcomeUnknown), true, domain.ErrOutcomeUnknown, false},
}

// TestReplicationErrorsKeepTheirCode: only a write that was refused before it
// was written names a leader, because the HTTP layer sends a request with a
// leader hint once more. A write with an unknown outcome must not be sent
// twice.
func TestReplicationErrorsKeepTheirCode(t *testing.T) {
	ctx := context.Background()
	for _, tc := range replicationFailures {
		db := openTestDB(t)
		repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
		results := NewResultRepository(db, time.UTC)
		task := leasedTask(t, repo, "replicated", scopeTenantA)
		waiting, err := repo.Enqueue(ctx, "waiting", `{}`, 0, "", 3, "", "", "", time.Time{}, scopeTenantA)
		if err != nil {
			t.Fatal(err)
		}
		for op, write := range map[string]func() error{
			"Set":    func() error { return db.Set([]byte("k"), []byte("v")) },
			"Delete": func() error { return db.Delete([]byte("k")) },
			"Enqueue": func() error {
				_, err := repo.Enqueue(ctx, "replicated", `{}`, 0, "", 3, "", "", "", time.Time{}, scopeTenantA)
				return err
			},
			"Heartbeat": func() error {
				_, err := repo.Heartbeat(ctx, task.ID, scopeWorker, scopeTenantA, 60)
				return err
			},
			"Progress": func() error {
				_, err := repo.Progress(ctx, task.ID, scopeWorker, scopeTenantA, json.RawMessage(`1`))
				return err
			},
			"CancelTask of a held task": func() error {
				_, err := repo.CancelTask(ctx, cancelOf(task, ""))
				return err
			},
			"CancelTask of a waiting task": func() error {
				_, err := repo.CancelTask(ctx, cancelOf(waiting, ""))
				return err
			},
			"Defer": func() error {
				_, err := repo.Defer(ctx, task.ID, scopeWorker, scopeTenantA, coretask.Deferral{}, coretask.Limits{MaxAttempts: 3})
				return err
			},
			"Nack": func() error {
				_, err := repo.Nack(ctx, task.ID, scopeWorker, scopeTenantA, coretask.Nack{Reason: "retry"}, coretask.Limits{MaxAttempts: 3})
				return err
			},
			"Finish": func() error {
				_, err := results.Finish(ctx, submissionBy(scopeWorker, scopeTenantA, task.ID, domain.StatusCompleted))
				return err
			},
		} {
			db.AttachReplicator(&failingReplicator{err: tc.err, leadsAfter: tc.leadsAfter})
			err := write()
			if got := domain.CodeOf(err); got != tc.code.Code {
				t.Errorf("%s, %s: %v has code %q, want %q", tc.name, op, err, got, tc.code.Code)
			}
			var hint domain.LeaderHint
			if errors.As(err, &hint) != tc.forwarded {
				t.Errorf("%s, %s: %v names a leader = %v, want %v", tc.name, op, err, !tc.forwarded, tc.forwarded)
			}
			if tc.forwarded && hint != nil && hint.LeaderHTTPAddr() != "http://new-leader" {
				t.Errorf("%s, %s: leader %q", tc.name, op, hint.LeaderHTTPAddr())
			}
		}
	}
}

// A claim that skips shards led elsewhere must still report a write of the
// same call whose outcome is unknown.
func TestIsNotLeaderDoesNotHideAnUnknownOutcome(t *testing.T) {
	refused := &NotLeaderError{LeaderURL: "http://new-leader"}
	if !isNotLeader(refused) || !isNotLeader(fmt.Errorf("commit claim: %w", refused)) {
		t.Fatal("a refused write is not recognized")
	}
	if isNotLeader(errors.Join(domain.ErrOutcomeUnknown, refused)) || isNotLeader(domain.ErrOutcomeUnknown) {
		t.Fatal("an unknown outcome is taken for a refused write")
	}
}

// The error of a write that this node may not take can ask the group again, for a caller
// that waits for the next leader.
func TestANotLeaderErrorAsksItsGroupAgain(t *testing.T) {
	db := openTestDB(t)
	group := &failingReplicator{failed: true}
	db.AttachReplicator(group)
	err := db.RequireWriteLeader()
	again, ok := errors.AsType[*NotLeaderError](err)
	if !ok {
		t.Fatalf("a follower answers %v", err)
	}
	if err := again.RequireWriteLeader(); !errors.Is(err, ErrNotLeader) {
		t.Errorf("asked again, a follower answers %v", err)
	}
	group.leadsAfter = true
	if err := again.RequireWriteLeader(); err != nil {
		t.Errorf("asked again, the leader answers %v", err)
	}
	alone := &NotLeaderError{LeaderURL: "http://leader"}
	if err := alone.RequireWriteLeader(); !errors.Is(err, ErrNotLeader) {
		t.Errorf("an error without a group answers %v", err)
	}
}
