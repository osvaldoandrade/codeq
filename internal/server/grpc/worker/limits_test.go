package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var declared = limits.Limits{MaxBodyBytes: 100, MaxResultBatch: 2, MaxClaimBatch: 5}

// resultOf is a failed result that carries size bytes.
func resultOf(taskID string, size int) *workerv1.Result {
	return &workerv1.Result{TaskId: taskID, Status: "FAILED", Error: strings.Repeat("e", size)}
}

// TestStreamResultsAreHeldToTheLimits: a result or a batch over a limit gets
// the code of the same request over HTTP, on every ack, and stores nothing.
func TestStreamResultsAreHeldToTheLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []*workerv1.Result
		want    string // empty when the results reach the service
	}{
		{"result at the limit", []*workerv1.Result{resultOf("t-1", 100)}, ""},
		{"result over the limit", []*workerv1.Result{resultOf("t-1", 101)}, domain.ErrPayloadTooLarge.Code},
		{"batch at both limits", []*workerv1.Result{resultOf("t-1", 50), resultOf("t-2", 50)}, ""},
		{"results of a batch over the limit together", []*workerv1.Result{resultOf("t-1", 60), resultOf("t-2", 60)}, domain.ErrPayloadTooLarge.Code},
		{"batch with too many results", []*workerv1.Result{resultOf("t-1", 1), nil, resultOf("t-3", 1)}, domain.ErrInvalidRequest.Code},
	} {
		// The backend answers every submission as one for an unknown task.
		backend := &recordingBackend{}
		srv := &Server{Results: backend, Limits: declared}
		sess := scopedSession(t)
		srv.handleResultBatch(context.Background(), sess, &workerv1.ResultBatch{Results: tc.results})
		acks := sent(t, sess).GetResultAckBatch().GetAcks()
		submitted := len(tc.results)
		if len(tc.results) == 1 {
			srv.handleResult(context.Background(), sess, tc.results[0])
			acks = append(acks, sent(t, sess).GetResultAck())
			submitted = 2
		}
		want := tc.want
		if want == "" {
			want = domain.ErrTaskNotFound.Code
		} else {
			submitted = 0
		}
		for i, ack := range acks {
			if ack.Code != want || ack.Ok || ack.TaskId != tc.results[min(i, len(tc.results)-1)].GetTaskId() {
				t.Errorf("%s: ack %d is %+v, want the code %s", tc.name, i, ack, want)
			}
		}
		if len(backend.calls) != submitted {
			t.Errorf("%s: the service saw %q, want %d results", tc.name, backend.calls, submitted)
		}
	}
}

// TestReadyCountIsHeldToTheLimit: a Ready that asks for too many tasks at once
// gets a server error with a code, and claims nothing.
func TestReadyCountIsHeldToTheLimit(t *testing.T) {
	for count, want := range map[int32]string{1: "reached", 5: "reached", 6: domain.ErrInvalidRequest.Code} {
		srv := &Server{Scheduler: failingBackend{err: &domain.Error{Code: domain.ErrTaskNotFound.Code, Message: "the backend was asked"}}, Limits: declared}
		sess := scopedSession(t)
		sess.grant = commandgrant.FromEventTypes([]string{"*"})
		srv.handleReady(context.Background(), context.Background(), sess, &workerv1.Ready{Commands: []string{"render"}, Count: count})
		got := sent(t, sess).GetError()
		if reached := got.GetCode() == domain.ErrTaskNotFound.Code; reached != (want == "reached") {
			t.Errorf("count %d: %+v, want %s", count, got, want)
		}
		if want != "reached" && (got.GetCode() != want || !strings.Contains(got.GetMessage(), "limits.maxClaimBatch")) {
			t.Errorf("count %d: %+v, want %s naming limits.maxClaimBatch", count, got, want)
		}
	}
}
