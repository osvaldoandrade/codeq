package tasks

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Platform ADR-0032 §4.8: a wildcard ("*") worker grant never matches a
// command beginning with "cf-"; a grant that names one keeps claiming it.

type claimRecorder struct {
	calls    int
	commands []domain.Command
}

func (r *claimRecorder) service() *mockSchedulerService {
	return &mockSchedulerService{
		claimFunc: func(_ context.Context, _ string, cmds []domain.Command, _ int, _ int, _ string) (*domain.Task, bool, error) {
			r.calls++
			r.commands = cmds
			if r.calls > 1 {
				return nil, false, nil
			}
			cmd := domain.Command("")
			if len(cmds) > 0 {
				cmd = cmds[0]
			}
			return &domain.Task{ID: "task-1", Command: cmd, Status: domain.StatusInProgress}, true, nil
		},
	}
}

func TestClaimTask_WildcardCannotClaimReservedCommand(t *testing.T) {
	for _, cmds := range [][]string{{"cf-logs"}, {"cf-communications"}, {"GENERATE_MASTER", "cf-logs"}} {
		rec := &claimRecorder{}
		ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": cmds}))
		setWorkerClaims(ctx, "legacy-producer", []string{"*"})
		NewClaimTaskController(rec.service()).Handle(ctx)
		if w.Code != http.StatusForbidden || rec.calls != 0 {
			t.Fatalf("%v: status=%d calls=%d, want 403 and no claim", cmds, w.Code, rec.calls)
		}
	}
}

func TestClaimTask_ExplicitReservedGrantStillClaims(t *testing.T) {
	rec := &claimRecorder{}
	ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": []string{"cf-logs"}}))
	setWorkerClaims(ctx, "logs-runtime", []string{"cf-logs"})
	NewClaimTaskController(rec.service()).Handle(ctx)
	if w.Code != http.StatusOK || !reflect.DeepEqual(rec.commands, []domain.Command{"cf-logs"}) {
		t.Fatalf("status=%d commands=%v, want 200 claiming cf-logs", w.Code, rec.commands)
	}

	// With no commands in the request, the named grant is the claim set.
	rec = &claimRecorder{}
	ctx, w = newTestContext(t, jsonBody(t, map[string]any{}))
	setWorkerClaims(ctx, "logs-runtime", []string{"cf-logs"})
	NewClaimTaskController(rec.service()).Handle(ctx)
	if w.Code != http.StatusOK || !reflect.DeepEqual(rec.commands, []domain.Command{"cf-logs"}) {
		t.Fatalf("empty request: status=%d commands=%v, want 200 claiming cf-logs", w.Code, rec.commands)
	}
}

func TestClaimTask_WildcardStillClaimsOrdinaryCommands(t *testing.T) {
	rec := &claimRecorder{}
	ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": []string{"GENERATE_MASTER", "topic-a"}}))
	setWorkerClaims(ctx, "legacy-producer", []string{"*"})
	NewClaimTaskController(rec.service()).Handle(ctx)
	if w.Code != http.StatusOK || !reflect.DeepEqual(rec.commands, []domain.Command{"GENERATE_MASTER", "topic-a"}) {
		t.Fatalf("status=%d commands=%v", w.Code, rec.commands)
	}

	// Neither an empty request nor the wildcard names a command, so none
	// reaches the scheduler, which refuses the claim.
	rec = &claimRecorder{}
	ctx, w = newTestContext(t, jsonBody(t, map[string]any{}))
	setWorkerClaims(ctx, "legacy-producer", []string{"*"})
	NewClaimTaskController(rec.service()).Handle(ctx)
	if w.Code != http.StatusOK || rec.commands != nil {
		t.Fatalf("empty request: status=%d commands=%v, want a claim for no command", w.Code, rec.commands)
	}
}

func TestBatchClaimTask_WildcardCannotClaimReservedCommand(t *testing.T) {
	for _, cmds := range [][]string{{"cf-logs"}, {"cf-communications"}, {"GENERATE_MASTER", "cf-communications"}} {
		rec := &claimRecorder{}
		ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": cmds, "count": 2}))
		setWorkerClaims(ctx, "legacy-producer", []string{"*"})
		NewBatchClaimTaskController(rec.service(), testLimits).Handle(ctx)
		if w.Code != http.StatusForbidden || rec.calls != 0 {
			t.Fatalf("%v: status=%d calls=%d, want 403 and no claim", cmds, w.Code, rec.calls)
		}
	}
}

func TestBatchClaimTask_ExplicitReservedGrantStillClaims(t *testing.T) {
	rec := &claimRecorder{}
	ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": []string{"cf-logs"}, "count": 2}))
	setWorkerClaims(ctx, "logs-runtime", []string{"cf-logs"})
	NewBatchClaimTaskController(rec.service(), testLimits).Handle(ctx)
	if w.Code != http.StatusOK || !reflect.DeepEqual(rec.commands, []domain.Command{"cf-logs"}) {
		t.Fatalf("status=%d commands=%v, want 200 claiming cf-logs", w.Code, rec.commands)
	}
}

func TestBatchClaimTask_WildcardStillClaimsOrdinaryCommands(t *testing.T) {
	rec := &claimRecorder{}
	ctx, w := newTestContext(t, jsonBody(t, map[string]any{"commands": []string{"GENERATE_MASTER"}, "count": 2}))
	setWorkerClaims(ctx, "legacy-producer", []string{"*"})
	NewBatchClaimTaskController(rec.service(), testLimits).Handle(ctx)
	if w.Code != http.StatusOK || !reflect.DeepEqual(rec.commands, []domain.Command{"GENERATE_MASTER"}) {
		t.Fatalf("status=%d commands=%v", w.Code, rec.commands)
	}
}
