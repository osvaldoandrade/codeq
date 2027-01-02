package suite

import (
	"net/http"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ExpectDocumentedError holds an answer that is no success to the error
// contract (docs/errors.md): a code whose status is the one answered, and a
// message. The end-to-end suites pass every answer they get through it.
func ExpectDocumentedError(t *testing.T, status int, body map[string]any, raw, label string) {
	t.Helper()
	if status < http.StatusBadRequest {
		return
	}
	code, _ := body["error"].(string)
	message, _ := body["message"].(string)
	if !slices.Contains(domain.ErrorCodes(), code) || ErrorStatus(t, code) != status || message == "" {
		t.Fatalf("%s: %d %s is no documented error: want a code of that status and a message", label, status, raw)
	}
}

// Refusal is a request that a route must refuse, and the code it must give.
type Refusal struct {
	Name  string
	Path  string
	Token string
	Body  any
	Code  *domain.Error
}

// ContractTasks are the tasks the walk sends requests about, one per state
// that decides an answer. All of them belong to the tenant of the static
// tokens but foreign and reserved, whose command takes a grant.
type ContractTasks struct{ Pending, Held, Finished, Foreign, Reserved string }

// ContractTasks makes them.
func (s *Suite) ContractTasks() ContractTasks {
	s.T.Helper()
	const command = "contract"
	var out ContractTasks
	out.Finished = s.CreateTask(StaticProducer, command)
	s.ClaimAll(command, 1)
	done := s.Call(http.MethodPost, "/v1/codeq/tasks/"+out.Finished+"/result", StaticWorker, map[string]any{fieldStatus: completed, fieldResult: OkResult})
	s.Expect(done, http.StatusOK, "", "finish a task")
	out.Held = s.CreateTask(StaticProducer, command)
	s.ClaimAll(command, 1)
	out.Pending = s.CreateTask(StaticProducer, command)
	named := s.Call(http.MethodPost, "/v1/codeq/tasks", s.ProducerToken("tenant-a"), map[string]any{fieldCommand: command, fieldPayload: 1, "taskId": "taken-by-another-tenant"})
	s.Expect(named, http.StatusAccepted, "", "a named task of another tenant")
	out.Foreign, _ = named.Body["id"].(string)
	out.Reserved = s.CreateTask(s.ScopedToken("tenant-a", nil, []string{"cf-contract"}), "cf-contract")
	return out
}
