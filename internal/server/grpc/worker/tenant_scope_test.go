package worker

import (
	"context"
	"strings"
	"testing"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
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

// scopedSession is a session of scopeWorker in scopeTenant whose outgoing
// events stay in its buffer for the test to read.
func scopedSession(t *testing.T) *streamSession {
	t.Helper()
	return &streamSession{
		workerID: scopeWorker,
		tenantID: scopeTenant,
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
	ctx := context.Background()
	completed := &workerv1.Result{TaskId: scopeTask, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}

	srv.handleHeartbeat(ctx, sess, &workerv1.Heartbeat{TaskId: scopeTask, ExtendSeconds: 30})
	if ack := sent(t, sess).GetHeartbeatAck(); ack == nil || ack.Ok || ack.Code != domain.ErrTaskNotFound.Code || ack.TaskId != scopeTask {
		t.Fatalf("heartbeat ack %+v", ack)
	}
	srv.handleAbandon(ctx, sess, &workerv1.Abandon{TaskId: scopeTask})
	if ack := sent(t, sess).GetAbandonAck(); ack == nil || ack.Ok || ack.Code != domain.ErrTaskNotFound.Code {
		t.Fatalf("abandon ack %+v", ack)
	}
	srv.handleNack(ctx, sess, &workerv1.Nack{TaskId: scopeTask})
	if ack := sent(t, sess).GetNackAck(); ack == nil || ack.Ok || ack.Dlq || ack.Code != domain.ErrTaskNotFound.Code {
		t.Fatalf("nack ack %+v", ack)
	}
	srv.handleDefer(ctx, sess, &workerv1.Defer{TaskId: scopeTask})
	if ack := sent(t, sess).GetDeferAck(); ack == nil || ack.Ok || ack.Dlq || ack.Code != domain.ErrTaskNotFound.Code || ack.ErrorMessage != domain.ErrTaskNotFound.Error() {
		t.Fatalf("defer ack %+v", ack)
	}
	srv.handleResult(ctx, sess, completed)
	if ack := sent(t, sess).GetResultAck(); ack == nil || ack.Ok || ack.Code != domain.ErrTaskNotFound.Code {
		t.Fatalf("result ack %+v", ack)
	}
	srv.handleResultBatch(ctx, sess, &workerv1.ResultBatch{Results: []*workerv1.Result{completed, completed}})
	batch := sent(t, sess).GetResultAckBatch()
	if batch == nil || len(batch.Acks) != 2 || batch.Acks[0].Ok || batch.Acks[0].Code != domain.ErrTaskNotFound.Code || batch.Acks[1].Code != domain.ErrTaskNotFound.Code {
		t.Fatalf("result batch ack %+v", batch)
	}

	who := "|" + scopeTask + "|" + scopeWorker + "|" + scopeTenant
	want := []string{"heartbeat" + who, "abandon" + who, "nack" + who, "defer" + who, "result" + who, "result-batch" + who, "result-batch" + who}
	if strings.Join(backend.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("backend calls:\n%s\nwant:\n%s", strings.Join(backend.calls, "\n"), strings.Join(want, "\n"))
	}
}
