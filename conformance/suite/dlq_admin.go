package suite

import (
	"net/http"
)

// PathAdminTask is where an administrator has a task.
func PathAdminTask(id string) string { return "/v1/codeq/admin/tasks/" + id }

// ExpectTaskStatus fails the test unless a task has a status.
func (s *Suite) ExpectTaskStatus(id, want string) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "read "+id)
	if r.Body[fieldStatus] != want {
		s.T.Fatalf("task %s: %s, want status %s", id, r.Raw, want)
	}
}
