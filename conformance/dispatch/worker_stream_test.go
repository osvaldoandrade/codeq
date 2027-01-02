package dispatch

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// TestWorkerStream_HelloAndClaim verifies the basic round-trip:
//   - Hello → HelloAck
//   - Producer enqueues a task via HTTP
//   - Worker sends Ready → server pushes Task
//   - Worker sends Result → server replies ResultAck(ok=true)
func TestWorkerStream_HelloAndClaim(t *testing.T) {
	t.Parallel()
	cfg := suite.OneToken(t)
	cfg.WorkerStreamAddr = node.Addresses(t, 1)[0]
	server := suite.StartWith(t, cfg)
	wait.Listening(t, cfg.WorkerStreamAddr)

	// Producer side: classic HTTP path, doesn't change.
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /tasks: %v", err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create returned %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Worker side: open gRPC stream.
	conn, err := grpc.NewClient(cfg.WorkerStreamAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial worker gRPC: %v", err)
	}
	defer conn.Close()
	client := workerv1.NewWorkerStreamClient(conn)
	stream, err := client.Stream(context.Background())
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}

	// Hello first.
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{
		Hello: &workerv1.Hello{Token: "dev-token"},
	}}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	ack, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv hello ack: %v", err)
	}
	helloAck, ok := ack.Event.(*workerv1.ServerEvent_HelloAck)
	if !ok {
		t.Fatalf("first response was %T, want HelloAck", ack.Event)
	}
	if helloAck.HelloAck.WorkerId == "" {
		t.Fatal("HelloAck missing worker id")
	}
	if helloAck.HelloAck.TenantId != "dev-tenant" {
		t.Fatalf("HelloAck tenant=%q, want dev-tenant", helloAck.HelloAck.TenantId)
	}

	// Ready → expect a Task assignment.
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: []string{"GENERATE_MASTER"}, LeaseSeconds: 60},
	}}); err != nil {
		t.Fatalf("send ready: %v", err)
	}
	got, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv task: %v", err)
	}
	taskEv, ok := got.Event.(*workerv1.ServerEvent_Task)
	if !ok {
		t.Fatalf("got %T, want Task; got=%+v", got.Event, got)
	}
	if taskEv.Task.Task.Id == "" {
		t.Fatal("Task assignment missing id")
	}

	// Result → expect ResultAck(ok=true).
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{
		Result: &workerv1.Result{
			TaskId:     taskEv.Task.Task.Id,
			Status:     "COMPLETED",
			ResultJson: []byte(`{"ok":true}`),
		},
	}}); err != nil {
		t.Fatalf("send result: %v", err)
	}
	got, err = stream.Recv()
	if err != nil {
		t.Fatalf("recv result ack: %v", err)
	}
	resAck, ok := got.Event.(*workerv1.ServerEvent_ResultAck)
	if !ok {
		t.Fatalf("got %T, want ResultAck", got.Event)
	}
	if !resAck.ResultAck.Ok {
		t.Fatalf("ResultAck not ok: %v", resAck.ResultAck)
	}
	if resAck.ResultAck.TaskId != taskEv.Task.Task.Id {
		t.Fatalf("ResultAck task id mismatch: got %s, want %s", resAck.ResultAck.TaskId, taskEv.Task.Task.Id)
	}
}
