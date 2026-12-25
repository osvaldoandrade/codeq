package workerclient

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestOnlyARefusedClaimEndsRun(t *testing.T) {
	for code, want := range map[string]*domain.Error{
		"invalid_request":        domain.ErrInvalidRequest,
		"event_type_not_allowed": domain.ErrEventTypeNotAllowed,
	} {
		err := claimRefused(&workerpb.ServerError{Code: code, Message: "why"})
		if !errors.Is(err, want) || domain.CodeOf(err) != code || !strings.Contains(err.Error(), "why") {
			t.Errorf("%s: %v, want an error with that code and its message", code, err)
		}
	}
	// A failure that passes, a scope only another message needs, and the
	// codes of a server that predates the contract.
	for _, code := range []string{"internal", "leader_unavailable", "outcome_unknown", "forbidden", "PermissionDenied", ""} {
		if err := claimRefused(&workerpb.ServerError{Code: code, Message: "why"}); err != nil {
			t.Errorf("%q ended Run with %v", code, err)
		}
	}
}

func TestRefusedAcksAreLoggedWithTheirCode(t *testing.T) {
	refused := &workerpb.ResultAck{TaskId: "t-2", Code: "task_not_in_progress", ErrorMessage: "task_not_in_progress: gone"}
	for name, ev := range map[string]*workerpb.ServerEvent{
		"result":       {Event: &workerpb.ServerEvent_ResultAck{ResultAck: refused}},
		"result batch": {Event: &workerpb.ServerEvent_ResultAckBatch{ResultAckBatch: &workerpb.ResultAckBatch{Acks: []*workerpb.ResultAck{{TaskId: "t-1", Ok: true}, refused}}}},
		"nack":         {Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: "t-2", Code: refused.Code}}},
		"defer":        {Event: &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{TaskId: "t-2", Code: refused.Code}}},
		"abandon":      {Event: &workerpb.ServerEvent_AbandonAck{AbandonAck: &workerpb.AbandonAck{TaskId: "t-2", Code: refused.Code}}},
		"heartbeat":    {Event: &workerpb.ServerEvent_HeartbeatAck{HeartbeatAck: &workerpb.HeartbeatAck{TaskId: "t-2", Code: refused.Code}}},
	} {
		var log strings.Builder
		s := &session{log: slog.New(slog.NewTextHandler(&log, nil))}
		s.logRefusedAck(ev)
		if lines := strings.Count(log.String(), "\n"); lines != 1 || !strings.Contains(log.String(), "taskId=t-2 code=task_not_in_progress") {
			t.Errorf("%s: log %q, want one line with the task and the code", name, log.String())
		}
	}
	var log strings.Builder
	s := &session{log: slog.New(slog.NewTextHandler(&log, nil))}
	s.logRefusedAck(&workerpb.ServerEvent{Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: "t-1", Ok: true}}})
	if log.Len() != 0 {
		t.Errorf("an accepted message was logged: %s", log.String())
	}
	s.logRefusedAck(&workerpb.ServerEvent{})
	if !strings.Contains(log.String(), "unknown server event") {
		t.Errorf("an event without a type was not logged: %q", log.String())
	}
}
