package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A client that chooses the IDs of its tasks may use one again as soon as it
// has deleted the first task (#839). These tests do it through the production
// server, with every way to claim a task.

// clusterLeader is the leader of three Raft voters, with its worker stream.
func clusterLeader(t *testing.T) *wakeupServer {
	t.Helper()
	c := startForwardCluster(t, fwdOptions{
		shards: 1, httpPeers: true,
		base: func(t *testing.T) *config.Config {
			t.Helper()
			cfg := staticForwardConfig(t)
			cfg.WorkerStreamAddr = freeAddr(t)
			return cfg
		},
		// The test ends with the leader it started with, busy machine or not.
		raft: func(cfg *config.RaftConfig) {
			cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 1000, 1000, 500
		},
	})
	leader := c.nodes[c.waitLeaderOfAll(20*time.Second)]
	wait.Listening(t, leader.app.Config.WorkerStreamAddr)
	return &wakeupServer{url: leader.server.URL, client: noRedirectClient, streamAddr: leader.app.Config.WorkerStreamAddr}
}

// claimOver claims ready tasks of command, each in its way, and returns their
// IDs.
var claimOver = map[string]func(t *testing.T, s *wakeupServer, command string) []string{
	"claim": func(t *testing.T, s *wakeupServer, command string) []string {
		t.Helper()
		return s.claimed(t, pathClaim, map[string]any{keyCommands: []string{command}})
	},
	"batch claim": func(t *testing.T, s *wakeupServer, command string) []string {
		t.Helper()
		return s.claimed(t, pathClaim+"/batch", map[string]any{keyCommands: []string{command}, "count": 5})
	},
	"stream": func(t *testing.T, s *wakeupServer, command string) []string {
		t.Helper()
		return s.streamed(t, command, 1)
	},
	"stream batch": func(t *testing.T, s *wakeupServer, command string) []string {
		t.Helper()
		return s.streamed(t, command, 5)
	},
}

func (s *wakeupServer) claimed(t *testing.T, path string, body map[string]any) []string {
	t.Helper()
	var out struct {
		ID    string `json:"id"`
		Tasks []struct {
			ID string `json:"id"`
		} `json:"tasks"`
	}
	status, raw := doJSON(t, context.Background(), http.MethodPost, s.url+path, fwdToken, body, &out)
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
func (s *wakeupServer) streamed(t *testing.T, command string, count int32) []string {
	t.Helper()
	stream, before := s.openStream(t), claimAttempts(t)
	stream.send(t, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{
		Ready: &workerpb.Ready{Commands: []string{command}, LeaseSeconds: 60, Count: count},
	}})
	wait.Until(t, wakeupTimeout, "the claim of "+command+" to end or to sleep", func() bool {
		return len(stream.events) > 0 || claimAttempts(t)-before >= 2
	})
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("leave: %v", err)
	}
	var ids []string
	for {
		select {
		case ev, open := <-stream.events:
			if !open {
				return ids
			}
			if ev.GetError() != nil {
				t.Fatalf("Ready answered with %v", ev)
			}
			if task := ev.GetTask().GetTask(); task != nil {
				ids = append(ids, task.GetId())
			}
			for _, task := range ev.GetTaskBatch().GetTasks() {
				ids = append(ids, task.GetId())
			}
		case <-time.After(wakeupTimeout):
			t.Fatal("the stream did not end")
		}
	}
}

// ready is how many ready tasks the admin view counts for command.
func (s *wakeupServer) ready(t *testing.T, command string) int {
	t.Helper()
	var stats struct {
		Ready *int `json:"ready"`
	}
	status, raw := doJSON(t, context.Background(), http.MethodGet, s.url+pathAdminQueues+"/"+command, fwdToken, nil, &stats)
	if status != http.StatusOK || stats.Ready == nil {
		t.Fatalf("counters of %s: %d %s", command, status, raw)
	}
	return *stats.Ready
}

func TestReusedTaskIDE2E(t *testing.T) {
	for name, start := range map[string]func(*testing.T) *wakeupServer{
		"one node": func(t *testing.T) *wakeupServer {
			t.Helper()
			return startWakeupServer(t, 4)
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

func (r reusedTask) deliveredOnce(t *testing.T, s *wakeupServer, way string) {
	t.Helper()
	claim, second := claimOver[way], r.first
	if r.moved {
		second += "-moved"
	}
	s.create(t, map[string]any{keyCommand: r.first, fwdTaskID: r.id})
	if status, raw := doJSON(t, context.Background(), http.MethodDelete, s.url+pathAdminTask(r.id), fwdToken, nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", status, raw)
	}
	if got := s.create(t, map[string]any{keyCommand: second, fwdTaskID: r.id, "priority": r.priority}); got != r.id {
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
		if n := s.ready(t, command); n != 0 {
			t.Fatalf("%d ready tasks counted under %s, want none", n, command)
		}
	}
}
