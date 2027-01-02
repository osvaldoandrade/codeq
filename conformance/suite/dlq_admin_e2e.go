package suite

import (
	"net/http"
)

func PathAdminTask(id string) string { return "/v1/codeq/admin/tasks/" + id }

func (s *Suite) ExpectTaskStatus(id, want string) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "read "+id)
	if r.Body["status"] != want {
		s.T.Fatalf("task %s: %s, want status %s", id, r.Raw, want)
	}
}
