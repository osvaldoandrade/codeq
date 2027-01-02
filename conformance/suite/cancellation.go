package suite

import (
	"net/http"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// PathCancel is where a producer cancels a task.
func PathCancel(id string) string { return "/v1/codeq/tasks/" + id + "/cancel" }

// Withdraw cancels the task id as a producer of its tenant and returns the
// answer.
func (s *Suite) Withdraw(id, reason string) Answered {
	s.T.Helper()
	r := s.Call(http.MethodPost, PathCancel(id), s.ProducerToken("local-tenant"), map[string]any{"reason": reason})
	s.Expect(r, http.StatusOK, "", "cancel")
	return r
}

// WorkerAnswer sends ev on a worker stream and returns the answer. The stream
// belongs to the worker whose tasks are cancelled, so it hears of that too.
func (s *Suite) WorkerAnswer(stream workerv1.WorkerStream_StreamClient, ev *workerv1.WorkerEvent) *workerv1.ServerEvent {
	s.T.Helper()
	if err := stream.Send(ev); err != nil {
		s.T.Fatalf("send %v: %v", ev, err)
	}
	for {
		answer, err := stream.Recv()
		if err != nil {
			s.T.Fatalf("no answer to %v: %v", ev, err)
		}
		if answer.GetTaskCancel() == nil {
			return answer
		}
	}
}
