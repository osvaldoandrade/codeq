package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0018 rule 2: the worker ID a client sends in Hello is a label inside
// the tenant of its token. Every lease-holder message of a session reaches
// the scheduler and the results service with the session's tenant.

const (
	scopeTenant = "tenant-b"
	scopeWorker = "worker-chosen-by-the-client"
	scopeTask   = "task-of-tenant-a"
)

// recordingBackend is a Scheduler and a ResultSubmitter that records who
// each call was made for and answers every one as an unknown task.
type recordingBackend struct {
	Scheduler
	calls []string
}

func (b *recordingBackend) note(op, taskID, workerID, tenantID string) {
	b.calls = append(b.calls, strings.Join([]string{op, taskID, workerID, tenantID}, "|"))
}

func (b *recordingBackend) Heartbeat(_ context.Context, taskID, workerID, tenantID string, _ int) (coretask.Extended, error) {
	b.note("heartbeat", taskID, workerID, tenantID)
	return coretask.Extended{}, domain.ErrTaskNotFound
}

func (b *recordingBackend) ReportProgress(_ context.Context, taskID, workerID, tenantID string, _ json.RawMessage) (bool, error) {
	b.note("progress", taskID, workerID, tenantID)
	return false, domain.ErrTaskNotFound
}

func (b *recordingBackend) Abandon(_ context.Context, taskID, workerID, tenantID string) (coretask.Returned, error) {
	b.note("abandon", taskID, workerID, tenantID)
	return coretask.Returned{}, domain.ErrTaskNotFound
}

func (b *recordingBackend) DeferTask(_ context.Context, taskID, workerID, tenantID string, _ int, _ string) (coretask.Returned, error) {
	b.note("defer", taskID, workerID, tenantID)
	return coretask.Returned{}, domain.ErrTaskNotFound
}

func (b *recordingBackend) NackTask(_ context.Context, taskID, workerID, tenantID string, _ coretask.Nack) (coretask.Returned, error) {
	b.note("nack", taskID, workerID, tenantID)
	return coretask.Returned{}, domain.ErrTaskNotFound
}

func (b *recordingBackend) Submit(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	b.note("result", taskID, req.WorkerID, req.TenantID)
	return nil, domain.ErrTaskNotFound
}

func (b *recordingBackend) BatchSubmit(_ context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	out := make([]domain.BatchSubmitResponse, len(items))
	for i, item := range items {
		b.note("result-batch", item.TaskID, item.SubmitResultRequest.WorkerID, item.SubmitResultRequest.TenantID)
		out[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: domain.ErrTaskNotFound}
	}
	return out, nil
}

// scopedSession is a session of scopeWorker in scopeTenant that may send every
// message. Its outgoing events stay in its buffer for the test to read.
func scopedSession(t *testing.T) *streamSession {
	t.Helper()
	return &streamSession{
		workerID: scopeWorker,
		tenantID: scopeTenant,
		claims:   &auth.Claims{Scopes: allScopes},
		ctx:      context.Background(),
		sendCh:   make(chan *workerv1.ServerEvent, 8),
	}
}

func sent(t *testing.T, sess *streamSession) *workerv1.ServerEvent {
	t.Helper()
	select {
	case ev := <-sess.sendCh:
		return ev
	default:
		t.Fatal("the handler sent no event")
		return nil
	}
}

func TestLeaseHolderMessagesCarryTheSessionTenant(t *testing.T) {
	backend := &recordingBackend{}
	srv := &Server{Scheduler: backend, Results: backend}
	sess := scopedSession(t)
	completed := &workerv1.Result{TaskId: scopeTask, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}

	why := &workerv1.Refusal{Code: domain.ErrTaskNotFound.Code, Message: domain.ErrTaskNotFound.Message}
	result := &workerv1.ResultAck{TaskId: scopeTask, Refusal: why}
	for _, tc := range []struct {
		message proto.Message
		want    *workerv1.ServerEvent
	}{
		{&workerv1.Heartbeat{TaskId: scopeTask, ExtendSeconds: 30}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_HeartbeatAck{HeartbeatAck: &workerv1.HeartbeatAck{TaskId: scopeTask, Refusal: why}}}},
		{&workerv1.Progress{TaskId: scopeTask, Value: []byte("1")}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ProgressAck{ProgressAck: &workerv1.ProgressAck{TaskId: scopeTask, Refusal: why}}}},
		{&workerv1.Abandon{TaskId: scopeTask}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_AbandonAck{AbandonAck: &workerv1.AbandonAck{TaskId: scopeTask, Refusal: why}}}},
		{&workerv1.Nack{TaskId: scopeTask}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: scopeTask, Refusal: why}}}},
		{&workerv1.Defer{TaskId: scopeTask}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: scopeTask, Refusal: why}}}},
		{completed, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAck{ResultAck: result}}},
		{&workerv1.ResultBatch{Results: []*workerv1.Result{completed, completed}}, &workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: &workerv1.ResultAckBatch{Acks: []*workerv1.ResultAck{result, result}}}}},
	} {
		if got := ask(t, srv, sess, tc.message); !proto.Equal(got, tc.want) {
			t.Fatalf("%T is answered with %v, want %v", tc.message, got, tc.want)
		}
	}

	who := "|" + scopeTask + "|" + scopeWorker + "|" + scopeTenant
	want := []string{"heartbeat" + who, "progress" + who, "abandon" + who, "nack" + who, "defer" + who, "result" + who, "result-batch" + who, "result-batch" + who}
	if strings.Join(backend.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("backend calls:\n%s\nwant:\n%s", strings.Join(backend.calls, "\n"), strings.Join(want, "\n"))
	}
}
