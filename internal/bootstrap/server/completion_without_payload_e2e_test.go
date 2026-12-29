package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// completeOnStream has a Go worker client complete the tasks ids of command, each
// with result. It runs one handler at a time, so every result goes out alone.
func (s *bindingSuite) completeOnStream(command string, ids []string, result map[string]any) {
	s.t.Helper()
	worker, err := workerclient.New(workerclient.Config{
		Addr: s.workerAddr, Token: staticWorkerTok, Insecure: true, Commands: []string{command}, Concurrency: 1,
	})
	if err != nil {
		s.t.Fatalf("worker client: %v", err)
	}
	defer worker.Close()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Completed(result) })
	}()
	defer func() { stop(); <-ended }()
	wait.Until(s.t, wait.DefaultTimeout, "the worker client to complete its tasks", func() bool {
		for _, id := range ids {
			if s.read(id)[keyStatus] != statusCompleted {
				return false
			}
		}
		return true
	})
}

// completeInOneMessage completes the tasks ids of command on a worker stream with
// one batch of results. Each has the payload result, or none when it is empty.
func (s *bindingSuite) completeInOneMessage(command string, ids []string, result string) {
	s.t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer stop()
	worker := s.workerV1(ctx, staticWorkerTok)
	claim := &workerv1.Ready{Commands: []string{command}, Count: int32(len(ids))}
	if got := answerTo(s.t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: claim}}).GetTaskBatch().GetTasks(); len(got) != len(ids) {
		s.t.Fatalf("the worker got %v, want the tasks %v", got, ids)
	}
	batch := &workerv1.ResultBatch{}
	for _, id := range ids {
		batch.Results = append(batch.Results, &workerv1.Result{TaskId: id, Status: statusCompleted, ResultJson: []byte(result)})
	}
	acks := answerTo(s.t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: batch}}).GetResultAckBatch().GetAcks()
	if len(acks) != len(ids) || slices.ContainsFunc(acks, func(ack *workerv1.ResultAck) bool { return !ack.GetOk() }) {
		s.t.Fatalf("a batch of %d results is answered with %v", len(ids), acks)
	}
}

// TestCompletionWithoutAPayloadE2E: a worker with nothing to report completes its
// tasks in each of the four ways to submit a result, and they are done after one
// delivery. Nobody invents a payload: the stored result has none, and the
// callback says null, as it does for a failure. The Go client documents
// Completed(nil) for such a task.
func TestCompletionWithoutAPayloadE2E(t *testing.T) {
	s := newBindingSuite(t)
	sink := newCaptureSink()
	hook := httptest.NewServer(sink)
	t.Cleanup(hook.Close)

	for name, complete := range map[string]func(command string, ids []string){
		"http": func(command string, ids []string) {
			s.claimAll(command, len(ids))
			for _, id := range ids {
				r := s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted})
				s.expect(r, http.StatusOK, "", "result over HTTP")
			}
		},
		"http-batch": func(command string, ids []string) {
			s.claimAll(command, len(ids))
			bare := func(id string) any { return map[string]any{fwdTaskID: id, keyStatus: statusCompleted} }
			r := s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: []any{bare(ids[0]), bare(ids[1])}})
			s.expect(r, http.StatusOK, "", "batch of results over HTTP")
		},
		"stream": func(command string, ids []string) {
			s.completeOnStream(command, ids, nil)
		},
		"stream-batch": func(command string, ids []string) {
			s.completeInOneMessage(command, ids, "")
		},
	} {
		command, ids := "bare-"+name, make([]string, 2)
		for i := range ids {
			r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: command, keyPayload: i, keyWebhook: hook.URL})
			s.expect(r, http.StatusAccepted, "", "create for "+name)
			ids[i], _ = r.body[keyID].(string)
		}
		complete(command, ids)
		for _, id := range ids {
			s.expectNoPayload(name, id, sink.wait(t, id, wait.DefaultTimeout))
		}
	}
}

// expectNoPayload checks the task id, its stored result and its callback.
func (s *bindingSuite) expectNoPayload(way, id string, callback map[string]any) {
	s.t.Helper()
	r := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
	s.expect(r, http.StatusOK, "", way+": read the result")
	task, _ := r.body["task"].(map[string]any)
	s.expectCounters(task, 1, 0, way)
	record, _ := r.body[keyResult].(map[string]any)
	if payload, named := record[keyResult]; named || record[keyStatus] != statusCompleted || task[keyStatus] != statusCompleted {
		s.t.Errorf("%s: the stored result is %v with the payload %v; want COMPLETED and no payload", way, r.raw, payload)
	}
	if payload, named := callback[keyResult]; !named || payload != nil || taskTold(callback)[keyStatus] != statusCompleted {
		s.t.Errorf("%s: the callback is %v; want COMPLETED and null as the result", way, callback)
	}
}
