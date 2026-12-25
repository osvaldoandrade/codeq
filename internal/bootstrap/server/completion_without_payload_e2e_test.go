package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// resultCounter counts what a worker client sends: results of their own and
// batches of them.
type resultCounter struct {
	grpc.ClientStream
	single, batches *atomic.Int32
}

func (c resultCounter) SendMsg(m any) error {
	if event, ok := m.(*workerpb.WorkerEvent); ok {
		if event.GetResult() != nil {
			c.single.Add(1)
		}
		if event.GetResultBatch() != nil {
			c.batches.Add(1)
		}
	}
	return c.ClientStream.SendMsg(m)
}

// completeOnStream has a Go worker client complete the tasks ids of command, each
// with result. The client asks for batch tasks at a time. It reports how many
// results it sent alone and how many batches.
func (s *bindingSuite) completeOnStream(command string, ids []string, batch int, result map[string]any) (single, batches int32) {
	s.t.Helper()
	sent := resultCounter{single: new(atomic.Int32), batches: new(atomic.Int32)}
	count := func(ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		stream, err := open(ctx, desc, conn, method, opts...)
		return resultCounter{stream, sent.single, sent.batches}, err
	}
	worker, err := workerclient.New(workerclient.Config{
		Addr: s.workerAddr, Token: staticWorkerTok, Commands: []string{command}, Concurrency: 1, BatchSize: batch,
		DialOptions: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStreamInterceptor(count)},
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
	return sent.single.Load(), sent.batches.Load()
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
			if single, batches := s.completeOnStream(command, ids, 1, nil); single != 2 || batches != 0 {
				t.Fatalf("the client sent %d results and %d batches, want each result alone", single, batches)
			}
		},
		"stream-batch": func(command string, ids []string) {
			if single, batches := s.completeOnStream(command, ids, 2, nil); single != 0 || batches != 1 {
				t.Fatalf("the client sent %d results and %d batches, want one batch", single, batches)
			}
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
	if payload, named := callback[keyResult]; !named || payload != nil || callback[keyStatus] != statusCompleted {
		s.t.Errorf("%s: the callback is %v; want COMPLETED and null as the result", way, callback)
	}
}
