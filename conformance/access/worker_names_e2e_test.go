package access

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const keyWorkerID = "workerId"

func workerNamed(name string) map[string]string {
	return map[string]string{"X-Worker-Id": name}
}

// workerRouteCalls are the calls of all routes that a worker can name itself on: the
// claims of command, and the lease-holder routes about the task id.
func workerRouteCalls(id, command string) map[string]routeCall {
	calls := leaseRouteCalls(id)
	calls["claim"] = routeCall{"/v1/codeq/tasks/claim", map[string]any{"commands": []string{command}}}
	calls["batch claim"] = routeCall{"/v1/codeq/tasks/claim/batch", map[string]any{"commands": []string{command}, "count": 1}}
	return calls
}

// TestAWorkerHearsThatItLostItsLease: two processes share a token. The first one stands
// still until its lease ends, and the second one gets the task. Whatever the first one
// asks for about the task afterwards is refused, on the leader and through a follower,
// and so is a request of the token without a name. The task stays with the second one.
func TestAWorkerHearsThatItLostItsLease(t *testing.T) {
	node.Parallel(t)
	const first, second = "renderer-1", "renderer-2"
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	leader := c.WaitLeaderOfAll(wait.DefaultTimeout)
	follower := c.Others(leader)[0]

	id := c.Create(follower, "dev-token", "GENERATE_MASTER")
	claimed := c.Call(follower, http.MethodPost, "/v1/codeq/tasks/claim", "dev-token", map[string]any{"commands": []string{"GENERATE_MASTER"}, "leaseSeconds": 1}, workerNamed(first))
	c.Expect(claimed, http.StatusOK, "", "claim of the first worker")
	if claimed.Body["id"] != id || claimed.Body[keyWorkerID] != first {
		t.Fatalf("the first worker claimed %s, want task %s for %s", claimed.Raw, id, first)
	}
	batch := c.Call(follower, http.MethodPost, "/v1/codeq/tasks/claim/batch", "dev-token", map[string]any{"commands": []string{"GENERATE_MASTER"}, "leaseSeconds": 600, "waitSeconds": 20, "count": 2}, workerNamed(second))
	c.Expect(batch, http.StatusOK, "", "claim of the second worker, once the lease of the first has ended")
	tasks, _ := batch.Body["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["id"] != id || tasks[0].(map[string]any)[keyWorkerID] != second {
		t.Fatalf("the second worker claimed %s, want task %s for %s", batch.Raw, id, second)
	}

	calls := leaseRouteCalls(id)
	for where, node := range map[string]int{"on the leader": leader, "through a follower": follower} {
		for who, header := range map[string]map[string]string{"the first worker": workerNamed(first), "a worker without a name": nil} {
			for op, call := range calls {
				label := op + " by " + who + " " + where
				r := c.Call(node, http.MethodPost, call.path, "dev-token", call.body, header)
				if op == "batch results" {
					c.Expect(r, http.StatusOK, "", label)
					if item := suite.BatchItems(t, r, label)[0]; item["error"] != domain.ErrNotLeaseOwner.Code {
						t.Fatalf("%s: %s, want %s", label, r.Raw, domain.ErrNotLeaseOwner.Code)
					}
					continue
				}
				c.Expect(r, http.StatusForbidden, domain.ErrNotLeaseOwner.Code, label)
			}
		}
	}
	for i, op := range []string{"heartbeat", "progress", "result"} {
		node := []int{leader, follower}[i%2]
		c.Expect(c.Call(node, http.MethodPost, calls[op].path, "dev-token", calls[op].body, workerNamed(second)), http.StatusOK, "", op+" by the second worker")
	}
}

// TestHowAWorkerMayNameItself: a name is refused on every worker route when it is not
// one. Otherwise it is what the claimed task has, and who holds the lease on every route
// about the task.
func TestHowAWorkerMayNameItself(t *testing.T) {
	t.Parallel()
	const command, subject = "named-over-http", "subject-of-the-token"
	s := suite.New(t)
	token := s.WorkerToken("tenant-a", subject)
	longest := strings.Repeat("w", domain.MaxWorkerIDLength)

	id := s.CreateTask(s.ProducerToken("tenant-a"), command)
	calls := workerRouteCalls(id, command)
	for _, name := range []string{"", longest + "w", "wörker"} {
		for op, call := range calls {
			r := s.CallWith(http.MethodPost, call.path, token, call.body, "X-Worker-Id", name)
			s.Expect(r, http.StatusBadRequest, domain.ErrInvalidRequest.Code, op+" as "+name)
			if r.Body["message"] != "invalid header 'X-Worker-Id' (use 1 to 255 printable ASCII characters)" {
				t.Errorf("%s as %q: %s", op, name, r.Raw)
			}
		}
	}

	for _, tc := range []struct {
		header []string
		want   string
	}{
		{nil, subject},
		{[]string{"X-Worker-Id", "renderer-7f9c4d5b6-x2x9k"}, "renderer-7f9c4d5b6-x2x9k"},
		{[]string{"X-Worker-Id", "host 7/slot 2"}, "host 7/slot 2"},
		{[]string{"X-Worker-Id", longest}, longest},
	} {
		r := s.CallWith(http.MethodPost, "/v1/codeq/tasks/claim", token, calls["claim"].body, tc.header...)
		s.Expect(r, http.StatusOK, "", "claim as "+tc.want)
		if r.Body["id"] != id || r.Body[keyWorkerID] != tc.want {
			t.Errorf("claimed %s, want task %s for %s", r.Raw, id, tc.want)
		}
		s.Expect(s.CallWith(http.MethodPost, calls["abandon"].path, token, nil, tc.header...), http.StatusOK, "", "abandon as "+tc.want)
	}

	for op := range leaseRouteCalls(id) {
		s.CreateTask(s.ProducerToken("tenant-a"), command)
		claimed := s.CallWith(http.MethodPost, "/v1/codeq/tasks/claim", token, calls["claim"].body, "X-Worker-Id", longest)
		s.Expect(claimed, http.StatusOK, "", "claim before the "+op)
		held, _ := claimed.Body["id"].(string)
		call := leaseRouteCalls(held)[op]
		r := s.CallWith(http.MethodPost, call.path, token, call.body, "X-Worker-Id", longest)
		s.Expect(r, http.StatusOK, "", op+" by the holder")
		if items, _ := r.Body["results"].([]any); op == "batch results" && (len(items) != 1 || items[0].(map[string]any)["error"] != nil) {
			t.Errorf("%s by the holder: %s", op, r.Raw)
		}
	}
}

// TestAWorkerHasOneNameOverHTTPAndOnAStream: a worker that got a task on a stream can
// report about it over HTTP.
func TestAWorkerHasOneNameOverHTTPAndOnAStream(t *testing.T) {
	t.Parallel()
	const command, name = "named-on-a-stream", "renderer-1"
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token := s.WorkerToken("tenant-a", "subject-of-the-token")
	id := s.CreateTask(s.ProducerToken("tenant-a"), command)
	stream, _, err := s.StreamAs(ctx, token, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	if event, err := stream.Recv(); err != nil || event.GetTask().GetTask().GetId() != id {
		t.Fatalf("the stream got %v, %v; want task %s", event, err, id)
	}
	result := leaseRouteCalls(id)["result"]
	s.Expect(s.Call(http.MethodPost, result.path, token, result.body), http.StatusForbidden, domain.ErrNotLeaseOwner.Code, "result of the subject")
	s.Expect(s.CallWith(http.MethodPost, result.path, token, result.body, "X-Worker-Id", name), http.StatusOK, "", "result of the worker on the stream")
}

// TestAFollowerPassesOnTheNameAndTheWait: a follower sends every request of a worker to
// the leader with the name, and gives a claim that waits, single or not, as much more
// time as it waits.
func TestAFollowerPassesOnTheNameAndTheWait(t *testing.T) {
	t.Parallel()
	const timeout, waitSeconds = 10 * time.Second, 5
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(suite.WakeupTimeout)
	follower := c.Others(leader)[0]
	var told sync.Map // the path by the name that came with it
	c.Nodes[leader].Meddle(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		name := r.Header.Get("X-Worker-Id")
		if name == "" {
			next.ServeHTTP(w, r)
			return
		}
		told.Store(name, r.URL.Path)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // the leader takes all the time that it has
	})
	t.Cleanup(func() { c.Nodes[leader].Meddle(nil) })
	var calls sync.WaitGroup
	for op, call := range workerRouteCalls("t-1", "forwarded") {
		waits := strings.HasSuffix(op, "claim")
		if waits {
			call.body["waitSeconds"] = waitSeconds
		}
		calls.Go(func() {
			name, start := "renderer-of-"+strings.ReplaceAll(op, " ", "-"), time.Now()
			r := c.Call(follower, http.MethodPost, call.path, "dev-token", call.body, map[string]string{"X-Worker-Id": name})
			took := time.Since(start)
			if r.Status != http.StatusGatewayTimeout {
				t.Errorf("%s through a follower whose leader says nothing: %d %s", op, r.Status, r.Raw)
			}
			if path, _ := told.Load(name); path != call.path {
				t.Errorf("%s: the leader was asked for %v by %s, want %s", op, path, name, call.path)
			}
			if longer := took > timeout+waitSeconds*time.Second; longer != waits {
				t.Errorf("%s: the leader had %s to answer; want %s, and %d s more: %v", op, took, timeout, waitSeconds, waits)
			}
		})
	}
	calls.Wait()
}
