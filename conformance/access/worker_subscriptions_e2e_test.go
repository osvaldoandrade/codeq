package access

import (
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// scopeOfSubscriptions opened the routes up to v0.8.0.
const scopeOfSubscriptions = "codeq:subscribe"

// TestTheSubscriptionRoutesAreGone: they answer like any path that the API does
// not have, whoever asks.
func TestTheSubscriptionRoutesAreGone(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	for who, token := range map[string]string{
		"nobody":                 "",
		"a producer":             suite.StaticProducer,
		"a worker":               suite.StaticWorker,
		"a worker with a grant":  s.WorkerToken("tenant-a", "worker-1", "render"),
		"a binding-scoped token": s.BindingToken("Subscribe", "acme", "orders", "pod-1", nil),
	} {
		for path, body := range map[string]map[string]any{
			"/v1/codeq/workers/subscriptions":                                                {"callbackUrl": "https://worker-7.example.com/ready"},
			"/v1/codeq/workers/subscriptions/0b0f7f0e-9d2f-4f0e-8f55-0d1a7c1f7a55/heartbeat": {},
		} {
			s.Expect(s.Call(http.MethodPost, path, token, body), http.StatusNotFound, domain.ErrNotFound.Code, who+" on "+path)
		}
	}
}

// TestATokenMayKeepTheScopeOfSubscriptions: tokens outlive an upgrade, so one
// with the scope works as it does without it, over HTTP and on the stream. The
// scope alone makes no worker of the token of a producer.
func TestATokenMayKeepTheScopeOfSubscriptions(t *testing.T) {
	t.Parallel()
	const command = "old-scope"
	s := suite.New(t)
	key := s.ScopedToken("tenant-a", append(strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"), scopeOfSubscriptions), []string{command})
	id := s.CreateTask(key, command)
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", key, map[string]any{"commands": []string{command}})
	s.Expect(claimed, http.StatusOK, "", "claim")
	if claimed.Body["id"] != id {
		t.Fatalf("claimed %s, want task %s", claimed.Raw, id)
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", key, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "result")

	streamed := s.CreateTask(key, command)
	if task, err := streamClaim(s, key, command); err != nil || task.GetId() != streamed {
		t.Errorf("claim on the stream: %v, %v; want task %s", task, err, streamed)
	}

	alone := s.ScopedToken("tenant-a", []string{scopeOfSubscriptions}, []string{command})
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", alone, map[string]any{"commands": []string{command}}), http.StatusForbidden, domain.ErrForbidden.Code, "claim with the scope alone")
	if _, err := streamClaim(s, alone, command); status.Code(err) != codes.PermissionDenied {
		t.Errorf("claim on the stream with the scope alone: %v, want %s", err, codes.PermissionDenied)
	}
}
