package tasks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// completeOnStream has a Go worker client complete the tasks ids of command, each
// with result. It runs one handler at a time, so every result goes out alone.
func completeOnStream(s *suite.Suite, command string, ids []string, result map[string]any) {
	s.T.Helper()
	worker, err := workerclient.New(workerclient.Config{
		Addr: s.WorkerAddr, Token: suite.StaticWorker, Insecure: true, Commands: []string{command}, Concurrency: 1,
	})
	if err != nil {
		s.T.Fatalf("worker client: %v", err)
	}
	defer worker.Close()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Completed(result) })
	}()
	defer func() { stop(); <-ended }()
	wait.Until(s.T, wait.DefaultTimeout, "the worker client to complete its tasks", func() bool {
		for _, id := range ids {
			if read(s, id)["status"] != "COMPLETED" {
				return false
			}
		}
		return true
	})
}

// completeInOneMessage completes the tasks ids of command on a worker stream with
// one batch of results. Each has the payload result, or none when it is empty.
func completeInOneMessage(s *suite.Suite, command string, ids []string, result string) {
	s.T.Helper()
	ctx, stop := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer stop()
	worker := s.WorkerV1(ctx, suite.StaticWorker)
	claim := &workerv1.Ready{Commands: []string{command}, Count: int32(len(ids))}
	if got := suite.AnswerTo(s.T, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: claim}}).GetTaskBatch().GetTasks(); len(got) != len(ids) {
		s.T.Fatalf("the worker got %v, want the tasks %v", got, ids)
	}
	batch := &workerv1.ResultBatch{}
	for _, id := range ids {
		batch.Results = append(batch.Results, &workerv1.Result{TaskId: id, Status: "COMPLETED", ResultJson: []byte(result)})
	}
	acks := suite.AnswerTo(s.T, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: batch}}).GetResultAckBatch().GetAcks()
	if len(acks) != len(ids) || slices.ContainsFunc(acks, func(ack *workerv1.ResultAck) bool { return !ack.GetOk() }) {
		s.T.Fatalf("a batch of %d results is answered with %v", len(ids), acks)
	}
}

// TestCompletionWithoutAPayloadE2E: a worker with nothing to report completes its
// tasks in each of the four ways to submit a result, and they are done after one
// delivery. Nobody invents a payload: the stored result has none, and the
// callback says null, as it does for a failure. The Go client documents
// Completed(nil) for such a task.
func TestCompletionWithoutAPayloadE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	sink := suite.NewCaptureSink()
	hook := httptest.NewServer(sink)
	t.Cleanup(hook.Close)

	for name, complete := range map[string]func(command string, ids []string){
		"http": func(command string, ids []string) {
			s.ClaimAll(command, len(ids))
			for _, id := range ids {
				r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED"})
				s.Expect(r, http.StatusOK, "", "result over HTTP")
			}
		},
		"http-batch": func(command string, ids []string) {
			s.ClaimAll(command, len(ids))
			bare := func(id string) any { return map[string]any{"taskId": id, "status": "COMPLETED"} }
			r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{bare(ids[0]), bare(ids[1])}})
			s.Expect(r, http.StatusOK, "", "batch of results over HTTP")
		},
		"stream": func(command string, ids []string) {
			completeOnStream(s, command, ids, nil)
		},
		"stream-batch": func(command string, ids []string) {
			completeInOneMessage(s, command, ids, "")
		},
	} {
		command, ids := "bare-"+name, make([]string, 2)
		for i := range ids {
			r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": command, "payload": i, "webhook": hook.URL})
			s.Expect(r, http.StatusAccepted, "", "create for "+name)
			ids[i], _ = r.Body["id"].(string)
		}
		complete(command, ids)
		for _, id := range ids {
			expectNoPayload(s, name, id, sink.Wait(t, id, wait.DefaultTimeout))
		}
	}
}

// expectNoPayload checks the task id, its stored result and its callback.
func expectNoPayload(s *suite.Suite, way, id string, callback map[string]any) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", way+": read the result")
	task, _ := r.Body["task"].(map[string]any)
	expectCounters(s, task, 1, 0, way)
	record, _ := r.Body["result"].(map[string]any)
	if payload, named := record["result"]; named || record["status"] != "COMPLETED" || task["status"] != "COMPLETED" {
		s.T.Errorf("%s: the stored result is %v with the payload %v; want COMPLETED and no payload", way, r.Raw, payload)
	}
	if payload, named := callback["result"]; !named || payload != nil || suite.TaskTold(callback)["status"] != "COMPLETED" {
		s.T.Errorf("%s: the callback is %v; want COMPLETED and null as the result", way, callback)
	}
}
