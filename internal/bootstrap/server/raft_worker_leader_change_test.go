package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// raftLinks are the Raft connections of a cluster, each through a proxy:
// raftLinks[a][b] carries the requests of node a to node b and their answers. With
// them a test moves the leadership while every node runs on.
type raftLinks map[string]map[string]*chaos.Proxy

// join makes a node reach its peers through the proxies.
func (l raftLinks) join(t *testing.T, cfg *config.RaftConfig) {
	t.Helper()
	l[cfg.SelfID] = map[string]*chaos.Proxy{}
	cfg.PeerDialAddrs = map[string]string{}
	for peer, addr := range cfg.Peers {
		if peer == cfg.SelfID {
			continue
		}
		proxy, err := chaos.NewProxy(addr)
		if err != nil {
			t.Fatalf("proxy from %s to %s: %v", cfg.SelfID, peer, err)
		}
		t.Cleanup(func() { _ = proxy.Close() })
		l[cfg.SelfID][peer], cfg.PeerDialAddrs[peer] = proxy, proxy.Addr()
	}
}

// lead makes a node the leader of all groups. While the requests of the other nodes
// go nowhere, the one that leads loses its lease, and only this node can win an
// election. It cannot either if it lacks an entry that they have. Then it catches up
// with the links healed, and tries again.
func (l raftLinks) lead(c *fwdCluster, node int) {
	c.t.Helper()
	groups := c.nodes[node].app.RaftGroups
	for range 10 {
		l.each(func(from string, link *chaos.Proxy) {
			if from != c.nodes[node].id {
				link.Block(chaos.Up)
				link.Block(chaos.Down)
			}
		})
		wait.Poll(5*time.Second, func() bool {
			for _, group := range groups {
				if !group.IsLeader() {
					return false
				}
			}
			return true
		})
		l.each(func(_ string, link *chaos.Proxy) { link.Heal() })
		if c.waitLeaderOfAll(20*time.Second) == node {
			return
		}
	}
	c.t.Fatalf("%s does not become the leader", c.nodes[node].id)
}

func (l raftLinks) each(do func(from string, link *chaos.Proxy)) {
	for from, links := range l {
		for _, link := range links {
			do(from, link)
		}
	}
}

// startWorker runs a worker with some slots that knows the stream of one node, until
// the test is over. It returns the number of tasks the worker has run.
func (c *fwdCluster) startWorker(node, slots int, before func()) *atomic.Int64 {
	c.t.Helper()
	n := c.nodes[node]
	wait.Listening(c.t, n.app.Config.WorkerStreamAddr)
	worker, err := workerclient.New(workerclient.Config{
		Addr: n.app.Config.WorkerStreamAddr, Token: fwdToken, WorkerID: "worker-of-" + n.id,
		Commands: []string{fwdCommand}, Concurrency: slots, LeaseSeconds: 2,
		Logger: slog.New(slog.NewTextHandler(c.t.Output(), nil)).With("node", n.id),
	})
	if err != nil {
		c.t.Fatalf("worker of %s: %v", n.id, err)
	}
	ran := new(atomic.Int64)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			before()
			ran.Add(1)
			return workerclient.Completed(map[string]any{"node": n.id})
		})
	}()
	c.t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			c.t.Errorf("the worker of %s ended with %v", n.id, err)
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
	parallelCluster(t)
	links := raftLinks{}
	c := startForwardCluster(t, fwdOptions{
		shards: 1, httpPeers: true,
		base: func(t *testing.T) *config.Config {
			t.Helper()
			cfg := staticForwardConfig(t)
			cfg.WorkerStreamAddr = freeAddr(t)
			return cfg
		},
		raft: func(cfg *config.RaftConfig) { links.join(t, cfg) },
	})
	const slots, tasks = 3, 10
	first := c.waitLeaderOfAll(20 * time.Second)
	second := c.others(first)[0]
	var gate hold.Gate
	t.Cleanup(gate.Open)
	ran := make([]*atomic.Int64, len(c.nodes))
	for node := range c.nodes {
		ran[node] = c.startWorker(node, slots, gate.Wait)
	}
	var created []string
	create := func() {
		t.Helper()
		for range tasks {
			wait.Until(t, wait.DefaultTimeout, "the leader to take a task", func() bool {
				r := c.call(first, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
				if r.status != http.StatusAccepted {
					return false
				}
				id, _ := r.body[keyID].(string)
				created = append(created, id)
				return true
			})
		}
	}
	completed := func(by int) {
		t.Helper()
		for _, id := range created {
			wait.Until(t, time.Minute, "a worker to complete "+id, func() bool {
				return c.call(by, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil).body[keyStatus] == statusCompleted
			})
		}
	}

	create()
	completed(first)
	for _, next := range []int{second, first} {
		gate.Close()
		create()
		wait.Until(t, wait.DefaultTimeout, "a task for every slot", func() bool { return gate.Waiting() == slots*len(ran) })
		links.lead(c, next)
		gate.Open()
		create()
		completed(next)
		// No worker has a task now, so its next one comes from this leader.
		before := make([]int64, len(ran))
		for node := range ran {
			before[node] = ran[node].Load()
		}
		for node, count := range ran {
			wait.Until(t, time.Minute, "a task of "+c.nodes[next].id+" for the worker of "+c.nodes[node].id, func() bool {
				create()
				return count.Load() > before[node]
			})
		}
		completed(next)
	}
}
