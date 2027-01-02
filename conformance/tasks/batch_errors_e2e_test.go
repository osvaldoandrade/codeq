package tasks

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const keyMessage = "message"

// expectOwnAnswers sends the refused requests alone, and then as items of
// batches: each in one of its own, all of them in one, and all of them before
// one that is taken. An item gets what the same request gets alone, and never
// answers for the batch.
func expectOwnAnswers(s *suite.Suite, path, list string, refused []suite.Refusal, taken map[string]any) {
	s.T.Helper()
	items, want := make([]any, len(refused)), make([]map[string]any, len(refused))
	for i, r := range refused {
		alone := s.Call(http.MethodPost, r.Path, r.Token, r.Body)
		s.Expect(alone, suite.ErrorStatus(s.T, r.Code.Code), r.Code.Code, r.Name+", alone")
		items[i], want[i] = r.Body, alone.Body
	}
	send := func(label string, items []any, want []map[string]any) []any {
		s.T.Helper()
		r := s.Call(http.MethodPost, path, refused[0].Token, map[string]any{list: items})
		answers, _ := r.Body["results"].([]any)
		if r.Status != http.StatusOK || len(answers) != len(items) {
			s.T.Errorf("%s: %d %s, want 200 with an answer for each of the %d items", label, r.Status, r.Raw, len(items))
			return nil
		}
		for i := range want {
			got, _ := answers[i].(map[string]any)
			if got["error"] != want[i]["error"] || got[keyMessage] != want[i][keyMessage] || got["result"] != nil || got["task"] != nil {
				s.T.Errorf("%s: item %d is answered with %v, want %v", label, i, got, want[i])
			}
		}
		return answers
	}
	for i, r := range refused {
		send(r.Name+", in a batch of its own", items[i:i+1], want[i:i+1])
	}
	send("all of them", items, want)
	if answers := send("before one that is taken", append(items, taken), want); answers != nil {
		if last, _ := answers[len(want)].(map[string]any); last["error"] != nil {
			s.T.Errorf("the item after the refused ones is answered with %v, want it taken", last)
		}
	}
}

func TestARefusedItemOfABatchIsAnsweredForItself(t *testing.T) {
	t.Parallel()
	t.Run("results", func(t *testing.T) {
		s := suite.New(t)
		tasks := s.ContractTasks()
		const command = "batched"
		done := s.CreateTask(suite.StaticProducer, command)
		s.ClaimAll(command, 1)
		elsewhere := s.CreateTask(suite.StaticProducer, command)
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", s.WorkerToken("local-tenant", "another-worker"), map[string]any{"commands": []string{command}}), http.StatusOK, "", "claim as another worker")

		result := func(id, status string, more ...string) map[string]any {
			body := map[string]any{"taskId": id, "status": status}
			for i := 0; i+1 < len(more); i += 2 {
				body[more[i]] = json.RawMessage(more[i+1])
			}
			return body
		}
		of := func(name string, body map[string]any, code *domain.Error) suite.Refusal {
			id, _ := body["taskId"].(string)
			return suite.Refusal{Name: name, Path: "/v1/codeq/tasks/" + id + "/result", Token: suite.StaticWorker, Body: body, Code: code}
		}
		expectOwnAnswers(s, "/v1/codeq/tasks/batch/results", "results", []suite.Refusal{
			of("cancel nobody has asked for", result(tasks.Held, "CANCELLED"), domain.ErrCancelNotRequested),
			of("unknown task", result("no-such-task", "COMPLETED"), domain.ErrTaskNotFound),
			of("task of another tenant", result(tasks.Foreign, "COMPLETED"), domain.ErrTaskNotFound),
			of("task nobody holds", result(tasks.Pending, "COMPLETED"), domain.ErrTaskNotInProgress),
			of("finished task", result(tasks.Finished, "COMPLETED"), domain.ErrTaskNotInProgress),
			of("task another worker holds", result(elsewhere, "COMPLETED"), domain.ErrNotLeaseOwner),
			of("failure without an error", result(tasks.Held, "FAILED"), domain.ErrInvalidRequest),
			of("unknown status", result(tasks.Held, "DONE"), domain.ErrInvalidRequest),
			of("number no client can read", result(tasks.Held, "COMPLETED", "result", `{"n":1e999}`), domain.ErrInvalidRequest),
		}, result(done, "COMPLETED"))
		s.ExpectTaskStatus(done, "COMPLETED")
		s.ExpectTaskStatus(tasks.Held, "IN_PROGRESS")
		s.ExpectTaskStatus(elsewhere, "IN_PROGRESS")

		nameless := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{map[string]any{"status": "COMPLETED"}}})
		if nameless.Status != http.StatusOK || !strings.Contains(nameless.Raw, domain.ErrTaskNotFound.Code) {
			t.Errorf("a result that names no task: %d %s, want 200 with task_not_found for the item", nameless.Status, nameless.Raw)
		}
	})

	t.Run("creates", func(t *testing.T) {
		s := suite.New(t)
		tasks := s.ContractTasks()
		create := func(more ...any) map[string]any {
			body := map[string]any{"command": "batched", "payload": 1}
			for i := 0; i+1 < len(more); i += 2 {
				body[more[i].(string)] = more[i+1]
			}
			return body
		}
		of := func(name string, body map[string]any, code *domain.Error) suite.Refusal {
			return suite.Refusal{Name: name, Path: "/v1/codeq/tasks", Token: suite.StaticProducer, Body: body, Code: code}
		}
		expectOwnAnswers(s, "/v1/codeq/tasks/batch", "tasks", []suite.Refusal{
			of("command with a slash", create("command", "a/b"), domain.ErrInvalidRequest),
			of("malformed runAt", create("runAt", "soon"), domain.ErrInvalidRequest),
			of("malformed webhook", create("webhook", "ftp://example.com"), domain.ErrInvalidRequest),
			of("two identities", create("taskId", "one", "idempotencyKey", "two"), domain.ErrInvalidRequest),
			of("deadline without the policy", create("expiresAt", "2999-01-01T00:00:00Z"), domain.ErrInvalidRequest),
			of("task ID of another tenant", create("taskId", tasks.Foreign), domain.ErrTaskIDConflict),
		}, create())
	})
}
