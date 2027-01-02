package suite

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// WorkerRoutes returns every worker route there is, by the table of scopes.
func WorkerRoutes(t *testing.T) []string {
	t.Helper()
	routes := slices.DeleteFunc(slices.Sorted(maps.Keys(RouteScopes)), func(row string) bool {
		return len(RouteScopes[row]) == 0 || strings.Contains(row, "/v1/codeq/admin/")
	})
	if len(routes) < 9 {
		t.Fatalf("the table has the worker routes %q, want at least 9", routes)
	}
	return routes
}

// StreamAs opens a worker stream with token for the worker that Hello names,
// and returns it with the name the session got.
func (s *Suite) StreamAs(ctx context.Context, token, workerID string) (workerv1.WorkerStream_StreamClient, string, error) {
	s.T.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		return nil, "", err
	}
	// The reason a session is refused for comes from Recv.
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token, WorkerId: workerID}}})
	ack, err := stream.Recv()
	return stream, ack.GetHelloAck().GetWorkerId(), err
}
