package tasks

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// clusterLeader is the leader of three Raft voters, with its worker stream. The test
// ends with the leader it started with (steadyTimeouts).
func clusterLeader(t *testing.T) *suite.Server {
	t.Helper()
	c := suite.StartTrio(t, suite.TrioOptions{
		Shards: 1, HTTPPeers: true,
		Base: func(t *testing.T) *node.Settings {
			t.Helper()
			cfg := suite.OneToken(t)
			cfg.WorkerStreamAddr = node.Addresses(t, 1)[0]
			return cfg
		},
	})
	leader := c.Nodes[c.WaitLeaderOfAll(20*time.Second)]
	wait.Listening(t, leader.Settings.WorkerStreamAddr)
	return &suite.Server{URL: leader.URL(), Client: suite.NoRedirectClient, StreamAddr: leader.Settings.WorkerStreamAddr, Node: leader.Node}
}

// claimOver claims ready tasks of command, each in its way, and returns their
// IDs.
var claimOver = map[string]func(t *testing.T, s *suite.Server, command string) []string{
	"claim": func(t *testing.T, s *suite.Server, command string) []string {
		t.Helper()
		return claimed(t, s, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{command}})
	},
	"batch claim": func(t *testing.T, s *suite.Server, command string) []string {
		t.Helper()
		return claimed(t, s, "/v1/codeq/tasks/claim/batch", map[string]any{"commands": []string{command}, "count": 5})
	},
	"stream": func(t *testing.T, s *suite.Server, command string) []string {
		t.Helper()
		return streamed(t, s, command, 1)
	},
	"stream batch": func(t *testing.T, s *suite.Server, command string) []string {
		t.Helper()
		return streamed(t, s, command, 5)
	},
}

func claimed(t *testing.T, s *suite.Server, path string, body map[string]any) []string {
	t.Helper()
	var out struct {
		ID    string `json:"id"`
		Tasks []struct {
			ID string `json:"id"`
		} `json:"tasks"`
	}
	status, raw := suite.DoJSON(t, context.Background(), http.MethodPost, s.URL+path, "dev-token", body, &out)
	if status != http.StatusOK && status != http.StatusNoContent {
		t.Fatalf("POST %s: %d %s", path, status, raw)
	}
	var ids []string
	if out.ID != "" {
		ids = append(ids, out.ID)
	}
	for _, task := range out.Tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

// streamed sends one Ready. The server answers it only when there is a task, so
// the worker leaves once its claim has looked twice, which is when it sleeps.
// The server sends what it has claimed before it ends the stream.
func streamed(t *testing.T, s *suite.Server, command string, count int32) []string {
	t.Helper()
	stream, before := s.OpenStream(t), s.ClaimAttempts(t)
	stream.Send(t, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60, Count: count},
	}})
	wait.Until(t, suite.WakeupTimeout, "the claim of "+command+" to end or to sleep", func() bool {
		return len(stream.Events) > 0 || s.ClaimAttempts(t)-before >= 2
	})
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("leave: %v", err)
	}
	var ids []string
	for {
		select {
		case ev, open := <-stream.Events:
			if !open {
				return ids
			}
			if ev.GetReadyRefused() != nil || ev.GetError() != nil {
				t.Fatalf("Ready answered with %v", ev)
			}
			if task := ev.GetTask().GetTask(); task != nil {
				ids = append(ids, task.GetId())
			}
			for _, task := range ev.GetTaskBatch().GetTasks() {
				ids = append(ids, task.GetId())
			}
		case <-time.After(suite.WakeupTimeout):
			t.Fatal("the stream did not end")
		}
	}
}

// ready is how many ready tasks the admin view counts for command.
func ready(t *testing.T, s *suite.Server, command string) int {
	t.Helper()
	var stats struct {
		Ready *int `json:"ready"`
	}
	status, raw := suite.DoJSON(t, context.Background(), http.MethodGet, s.URL+"/v1/codeq/admin/queues/"+command, "dev-token", nil, &stats)
	if status != http.StatusOK || stats.Ready == nil {
		t.Fatalf("counters of %s: %d %s", command, status, raw)
	}
	return *stats.Ready
}

func TestReusedTaskIDE2E(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(*testing.T) *suite.Server{
		"one node": func(t *testing.T) *suite.Server {
			t.Helper()
			return suite.Start(t, 4)
		},
		"raft": clusterLeader,
	} {
		t.Run(name, func(t *testing.T) {
			s, run := start(t), 0
			for way := range claimOver {
				for _, again := range []reusedTask{{}, {moved: true}, {priority: 7}} {
					run++
					again.id, again.first = fmt.Sprintf("reused-%d", run), fmt.Sprintf("first-%d", run)
					t.Run(fmt.Sprintf("%s, another command: %v, priority: %d", way, again.moved, again.priority), func(t *testing.T) {
						again.deliveredOnce(t, s, way)
					})
				}
			}
		})
	}
}

// reusedTask is a task created under the ID of one that was deleted while it
// waited under the command first, at priority 0.
type reusedTask struct {
	id, first string
	moved     bool // to another command
	priority  int
}

func (r reusedTask) deliveredOnce(t *testing.T, s *suite.Server, way string) {
	t.Helper()
	claim, second := claimOver[way], r.first
	if r.moved {
		second += "-moved"
	}
	s.Create(t, map[string]any{"command": r.first, "taskId": r.id})
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodDelete, s.URL+suite.PathAdminTask(r.id), "dev-token", nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", status, raw)
	}
	if got := s.Create(t, map[string]any{"command": second, "taskId": r.id, "priority": r.priority}); got != r.id {
		t.Fatalf("created %s, want %s", got, r.id)
	}
	if r.moved {
		if got := claim(t, s, r.first); len(got) != 0 {
			t.Fatalf("a worker of the old command got %v", got)
		}
	}
	if got := claim(t, s, second); !slices.Equal(got, []string{r.id}) {
		t.Fatalf("a worker of the new command got %v, want %s", got, r.id)
	}
	if got := claim(t, s, second); len(got) != 0 {
		t.Fatalf("%v delivered again", got)
	}
	for _, command := range []string{r.first, second} {
		if n := ready(t, s, command); n != 0 {
			t.Fatalf("%d ready tasks counted under %s, want none", n, command)
		}
	}
}
