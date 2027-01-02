package leader

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// startWorker runs a worker with some slots that knows the stream of one node, until
// the test is over. It returns the number of tasks the worker has run.
func startWorker(c *suite.Trio, node, slots int, before func()) *atomic.Int64 {
	c.T.Helper()
	n := c.Nodes[node]
	wait.Listening(c.T, n.Settings.WorkerStreamAddr)
	worker, err := workerclient.New(workerclient.Config{
		Addr: n.Settings.WorkerStreamAddr, Token: "dev-token", WorkerID: "worker-of-" + n.ID,
		Commands: []string{"GENERATE_MASTER"}, Concurrency: slots, LeaseSeconds: 2,
		Logger: slog.New(slog.NewTextHandler(c.T.Output(), nil)).With("node", n.ID),
	})
	if err != nil {
		c.T.Fatalf("worker of %s: %v", n.ID, err)
	}
	ran := new(atomic.Int64)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			before()
			ran.Add(1)
			return workerclient.Completed(map[string]any{"node": n.ID})
		})
	}()
	c.T.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			c.T.Errorf("the worker of %s ended with %v", n.ID, err)
		}
		_ = worker.Close()
	})
	return ran
}

// TestWorkersAcrossLeaderChanges: three workers, each of which knows another node. Only
// the node that leads hands out tasks, and the others send their worker there. The
// leadership moves to the second node and back to the first, and the workers go along:
// each of them gets tasks from every leader. Every task is completed, also those that a
// worker held when the leadership moved.
func TestWorkersAcrossLeaderChanges(t *testing.T) {
	node.Parallel(t)
	links := suite.RaftLinks{}
	c := suite.StartTrio(t, suite.TrioOptions{
		Shards: 1, HTTPPeers: true,
		Base: func(t *testing.T) *node.Settings {
			t.Helper()
			cfg := suite.OneToken(t)
			cfg.WorkerStreamAddr = node.Addresses(t, 1)[0]
			return cfg
		},
		Raft: func(cfg *node.RaftSettings) { links.Join(t, cfg) },
	})
	const slots, tasks = 3, 10
	first := c.WaitLeaderOfAll(20 * time.Second)
	second := c.Others(first)[0]
	var gate hold.Gate
	t.Cleanup(gate.Open)
	ran := make([]*atomic.Int64, len(c.Nodes))
	for node := range c.Nodes {
		ran[node] = startWorker(c, node, slots, gate.Wait)
	}
	var created []string
	create := func() {
		t.Helper()
		for range tasks {
			wait.Until(t, wait.DefaultTimeout, "the leader to take a task", func() bool {
				r := c.Call(first, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
				if r.Status != http.StatusAccepted {
					return false
				}
				id, _ := r.Body["id"].(string)
				created = append(created, id)
				return true
			})
		}
	}
	completed := func(by int) {
		t.Helper()
		for _, id := range created {
			wait.Until(t, time.Minute, "a worker to complete "+id, func() bool {
				return c.Call(by, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil).Body["status"] == "COMPLETED"
			})
		}
	}

	create()
	completed(first)
	for _, next := range []int{second, first} {
		gate.Close()
		create()
		wait.Until(t, wait.DefaultTimeout, "a task for every slot", func() bool { return gate.Waiting() == slots*len(ran) })
		links.Lead(c, next)
		gate.Open()
		create()
		completed(next)
		// No worker has a task now, so its next one comes from this leader.
		before := make([]int64, len(ran))
		for node := range ran {
			before[node] = ran[node].Load()
		}
		for node, count := range ran {
			wait.Until(t, time.Minute, "a task of "+c.Nodes[next].ID+" for the worker of "+c.Nodes[node].ID, func() bool {
				create()
				return count.Load() > before[node]
			})
		}
		completed(next)
	}
}
