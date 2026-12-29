package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Processes that share a token are one worker over HTTP, unless each one names itself
// in the header X-Worker-Id (issue #906).

const keyWorkerID = "workerId"

func workerNamed(name string) map[string]string {
	return map[string]string{middleware.HeaderWorkerID: name}
}

// workerRouteCalls are the calls of all routes that a worker can name itself on: the
// claims of command, and the lease-holder routes about the task id.
func workerRouteCalls(id, command string) map[string]routeCall {
	calls := leaseRouteCalls(id)
	calls["claim"] = routeCall{pathClaim, map[string]any{keyCommands: []string{command}}}
	calls["batch claim"] = routeCall{pathClaim + "/batch", map[string]any{keyCommands: []string{command}, keyCount: 1}}
	return calls
}

// TestAWorkerHearsThatItLostItsLease: two processes share a token. The first one stands
// still until its lease ends, and the second one gets the task. Whatever the first one
// asks for about the task afterwards is refused, on the leader and through a follower,
// and so is a request of the token without a name. The task stays with the second one.
func TestAWorkerHearsThatItLostItsLease(t *testing.T) {
	parallelCluster(t)
	const first, second = "renderer-1", "renderer-2"
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.WorkerNames.Since())
	leader := c.waitLeaderOfAll(wait.DefaultTimeout)
	follower := c.others(leader)[0]

	id := c.create(follower, fwdToken, fwdCommand)
	claimed := c.call(follower, http.MethodPost, pathClaim, fwdToken, map[string]any{keyCommands: []string{fwdCommand}, fwdLease: 1}, workerNamed(first))
	c.expect(claimed, http.StatusOK, "", "claim of the first worker")
	if claimed.body[keyID] != id || claimed.body[keyWorkerID] != first {
		t.Fatalf("the first worker claimed %s, want task %s for %s", claimed.raw, id, first)
	}
	batch := c.call(follower, http.MethodPost, pathClaim+"/batch", fwdToken, map[string]any{keyCommands: []string{fwdCommand}, fwdLease: 600, keyWaitSeconds: 20, keyCount: 2}, workerNamed(second))
	c.expect(batch, http.StatusOK, "", "claim of the second worker, once the lease of the first has ended")
	tasks, _ := batch.body[keyTasks].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)[keyID] != id || tasks[0].(map[string]any)[keyWorkerID] != second {
		t.Fatalf("the second worker claimed %s, want task %s for %s", batch.raw, id, second)
	}

	calls := leaseRouteCalls(id)
	for where, node := range map[string]int{"on the leader": leader, "through a follower": follower} {
		for who, header := range map[string]map[string]string{"the first worker": workerNamed(first), "a worker without a name": nil} {
			for op, call := range calls {
				label := op + " by " + who + " " + where
				r := c.call(node, http.MethodPost, call.path, fwdToken, call.body, header)
				if op == "batch results" {
					c.expect(r, http.StatusOK, "", label)
					if item := batchItems(t, r, label)[0]; item[keyError] != domain.ErrNotLeaseOwner.Code {
						t.Fatalf("%s: %s, want %s", label, r.raw, domain.ErrNotLeaseOwner.Code)
					}
					continue
				}
				c.expect(r, http.StatusForbidden, domain.ErrNotLeaseOwner.Code, label)
			}
		}
	}
	for i, op := range []string{"heartbeat", "progress", "result"} {
		node := []int{leader, follower}[i%2]
		c.expect(c.call(node, http.MethodPost, calls[op].path, fwdToken, calls[op].body, workerNamed(second)), http.StatusOK, "", op+" by the second worker")
	}
}

// TestHowAWorkerMayNameItself: a name is refused on every worker route when it is not
// one. Otherwise it is what the claimed task has, and who holds the lease on every route
// about the task.
func TestHowAWorkerMayNameItself(t *testing.T) {
	const command, subject = "named-over-http", "subject-of-the-token"
	s := newBindingSuite(t)
	token := s.workerToken(isoTenantA, subject)
	longest := strings.Repeat("w", domain.MaxWorkerIDLength)

	id := s.createTask(s.producerToken(isoTenantA), command)
	calls := workerRouteCalls(id, command)
	for _, name := range []string{"", longest + "w", "wörker"} {
		for op, call := range calls {
			r := s.callWith(http.MethodPost, call.path, token, call.body, middleware.HeaderWorkerID, name)
			s.expect(r, http.StatusBadRequest, domain.ErrInvalidRequest.Code, op+" as "+name)
			if r.body["message"] != "invalid header 'X-Worker-Id' (use 1 to 255 printable ASCII characters)" {
				t.Errorf("%s as %q: %s", op, name, r.raw)
			}
		}
	}

	for _, tc := range []struct {
		header []string
		want   string
	}{
		{nil, subject},
		{[]string{middleware.HeaderWorkerID, "renderer-7f9c4d5b6-x2x9k"}, "renderer-7f9c4d5b6-x2x9k"},
		{[]string{middleware.HeaderWorkerID, "host 7/slot 2"}, "host 7/slot 2"},
		{[]string{middleware.HeaderWorkerID, longest}, longest},
	} {
		r := s.callWith(http.MethodPost, pathClaim, token, calls["claim"].body, tc.header...)
		s.expect(r, http.StatusOK, "", "claim as "+tc.want)
		if r.body[keyID] != id || r.body[keyWorkerID] != tc.want {
			t.Errorf("claimed %s, want task %s for %s", r.raw, id, tc.want)
		}
		s.expect(s.callWith(http.MethodPost, calls["abandon"].path, token, nil, tc.header...), http.StatusOK, "", "abandon as "+tc.want)
	}

	for op := range leaseRouteCalls(id) {
		s.createTask(s.producerToken(isoTenantA), command)
		claimed := s.callWith(http.MethodPost, pathClaim, token, calls["claim"].body, middleware.HeaderWorkerID, longest)
		s.expect(claimed, http.StatusOK, "", "claim before the "+op)
		held, _ := claimed.body[keyID].(string)
		call := leaseRouteCalls(held)[op]
		r := s.callWith(http.MethodPost, call.path, token, call.body, middleware.HeaderWorkerID, longest)
		s.expect(r, http.StatusOK, "", op+" by the holder")
		if items, _ := r.body[keyResults].([]any); op == "batch results" && (len(items) != 1 || items[0].(map[string]any)[keyError] != nil) {
			t.Errorf("%s by the holder: %s", op, r.raw)
		}
	}
}

// TestAWorkerHasOneNameOverHTTPAndOnAStream: a worker that got a task on a stream can
// report about it over HTTP.
func TestAWorkerHasOneNameOverHTTPAndOnAStream(t *testing.T) {
	const command, name = "named-on-a-stream", "renderer-1"
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token := s.workerToken(isoTenantA, "subject-of-the-token")
	id := s.createTask(s.producerToken(isoTenantA), command)
	stream, _, err := s.streamAs(ctx, token, name)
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
	s.expect(s.call(http.MethodPost, result.path, token, result.body), http.StatusForbidden, domain.ErrNotLeaseOwner.Code, "result of the subject")
	s.expect(s.callWith(http.MethodPost, result.path, token, result.body, middleware.HeaderWorkerID, name), http.StatusOK, "", "result of the worker on the stream")
}

// TestNoNameBelowItsClusterVersion: while a member of the cluster may not know the
// header, it changes nothing, so a lease does not depend on the way of a request.
func TestNoNameBelowItsClusterVersion(t *testing.T) {
	const command, subject = "named-too-early", "subject-of-the-token"
	s := newBindingSuiteWith(t, pinAt(int(clusterversion.WorkerNames.Since())-1))
	token := s.workerToken(isoTenantA, subject)
	s.createTask(s.producerToken(isoTenantA), command)
	claimed := s.callWith(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}}, middleware.HeaderWorkerID, "renderer-1")
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body[keyWorkerID] != subject {
		t.Fatalf("claimed %s, want a task for %s", claimed.raw, subject)
	}
	id, _ := claimed.body[keyID].(string)
	for _, name := range []string{"renderer-2", ""} {
		s.expect(s.callWith(http.MethodPost, pathTasks+"/"+id+"/heartbeat", token, nil, middleware.HeaderWorkerID, name), http.StatusOK, "", "heartbeat as "+name)
	}
}

// followerOf is a Raft group whose leader is another node.
type followerOf string

func (addr followerOf) RequireWriteLeader() error { return ledBy(addr) }

func (addr followerOf) RequireCurrentLeader(context.Context) error { return ledBy(addr) }

func (addr followerOf) LeadershipMark() leadership.Mark { return leadership.Mark{} }

func (addr followerOf) ConfirmLeadership(context.Context, leadership.Mark) error { return ledBy(addr) }

type ledBy string

func (addr ledBy) Error() string { return "the leader is " + string(addr) }

func (addr ledBy) LeaderHTTPAddr() string { return string(addr) }

// toLeader answers what a follower sends to the leader.
type toLeader func(*http.Request) *http.Response

func (answer toLeader) RoundTrip(r *http.Request) (*http.Response, error) { return answer(r), nil }

// TestAFollowerPassesOnTheNameAndTheWait: a follower sends every request of a worker to
// the leader with the name, and gives a claim that waits, single or not, as much more
// time as it waits.
func TestAFollowerPassesOnTheNameAndTheWait(t *testing.T) {
	t.Parallel()
	const name, leader, timeout, waitSeconds = "renderer-1", "http://leader.invalid", 100 * time.Millisecond, 2
	sent := make(chan *http.Request, 1)
	transport := toLeader(func(r *http.Request) *http.Response {
		sent <- r
		<-r.Context().Done() // the leader takes all the time that it has
		answer := httptest.NewRecorder()
		answer.Header().Set("Content-Type", "application/json")
		answer.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(answer).Encode(domain.ErrInternal)
		return answer.Result()
	})
	s := newBindingSuiteWith(t, func(*config.Config) {}, func(app *Application) {
		app.LeaderForward = leaderforward.New(leaderforward.Config{
			Peers:     func() map[string]string { return map[string]string{"leader": leader} },
			Groups:    []leaderforward.Leadership{followerOf(leader)},
			Transport: transport,
			Timeout:   timeout,
		})
	})
	token := s.workerToken(isoTenantA, "subject-of-the-token")
	for op, call := range workerRouteCalls("t-1", "forwarded") {
		waits := strings.HasSuffix(op, "claim")
		if waits {
			call.body[keyWaitSeconds] = waitSeconds
		}
		start := time.Now()
		r := s.callWith(http.MethodPost, call.path, token, call.body, middleware.HeaderWorkerID, name)
		took := time.Since(start)
		s.expect(r, http.StatusInternalServerError, domain.ErrInternal.Code, op+" through a follower")
		forwarded := <-sent
		if got := forwarded.Header.Get(middleware.HeaderWorkerID); got != name {
			t.Errorf("%s: the leader was told the name %q, want %q", op, got, name)
		}
		if longer := took > waitSeconds*time.Second; longer != waits {
			t.Errorf("%s: the leader had %s to answer; want %s, and %d s more: %v", op, took, timeout, waitSeconds, waits)
		}
	}
}
