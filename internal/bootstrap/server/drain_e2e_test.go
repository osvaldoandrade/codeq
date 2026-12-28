package server

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// drain stops a node as SIGTERM stops a process: its listener closes too.
func (c *versionCluster) drain(n *versionNode) {
	c.t.Helper()
	if err := n.app.Drain(context.Background(), n.server.Config, "a test"); err != nil {
		c.t.Errorf("%s: %v", n.id, err)
	}
	n.app = nil
}

// comeBack starts a node that was drained, at the address that it had.
func (c *versionCluster) comeBack(n *versionNode, change func(*config.Config)) {
	c.t.Helper()
	c.start(n, current, change)
	lis, err := net.Listen("tcp", n.server.Listener.Addr().String())
	if err != nil {
		c.t.Fatal(err)
	}
	n.server.Close()
	n.server = &httptest.Server{Listener: lis, Config: &http.Server{Handler: n}}
	n.server.Start()
	waitReadiness(c.t, n.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
}

// shardsLed counts the shards that a node leads.
func (n *versionNode) shardsLed() (count int) {
	for _, g := range n.app.RaftGroups {
		if g.IsLeader() {
			count++
		}
	}
	return count
}

// gather makes one node the leader of every shard and returns it.
func (c *versionCluster) gather(shards int) *versionNode {
	c.t.Helper()
	var leader *versionNode
	wait.Until(c.t, 60*time.Second, "one node to lead every shard", func() bool {
		for _, n := range c.nodes {
			if n.app != nil && n.shardsLed() == shards {
				leader = n
				return true
			}
			if n.app != nil && n.shardsLed() > 0 && !n.app.RaftGroups[0].IsLeader() {
				ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
				n.app.drain.rt.handover().Leave(ctx, "for_a_test")
				cancel()
			}
		}
		return false
	})
	return leader
}

// startSharded starts a cluster in which one node leads every shard. changes edit the
// configuration of each node.
func startSharded(t *testing.T, shards int, changes ...func(*config.Config)) (c *versionCluster, sharded func(*config.Config)) {
	t.Helper()
	c = newVersionCluster(t)
	sharded = func(cfg *config.Config) {
		self := slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n.id == cfg.Raft.SelfID })
		cfg.PersistenceConfig = raftStorage(c.nodes[self].dir, shards, false)
		for _, change := range changes {
			change(cfg)
		}
	}
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], current, sharded)
	}
	c.gather(shards)
	return c, sharded
}

// TestARollingRestartUnderLoad is what the drain is for. Every node of a cluster stops
// and comes back, one after the other, and each time it is the one that leads. A client
// repeats a create that has failed once, on another node, and that is always enough.
func TestARollingRestartUnderLoad(t *testing.T) {
	const shards = 4
	c, sharded := startSharded(t, shards, lastingLead)
	load := startWorkload(t, c.nodes...)
	for range c.nodes {
		leader := c.gather(shards)
		leader.app.drain.balancer = 200 * time.Millisecond
		load.measure()
		began := time.Now()
		c.drain(leader)
		took := time.Since(began)
		c.comeBack(leader, sharded)
		load.goesOn(t)
		t.Logf("%s led %d shards and stopped in %s; no create for %s", leader.id, shards, took.Round(time.Millisecond), load.gap().Round(time.Millisecond))
	}
	if twice := load.failedTwice(); len(twice) > 0 {
		t.Errorf("%d creates have failed twice: %v", len(twice), twice[:min(5, len(twice))])
	}
	load.expectKept(t, c.nodes[0])
}

// drainInBackground stops a node that then waits for load balancers. Its done channel
// gets what the drain returns, and hurry is the second signal.
func (c *versionCluster) drainInBackground(n *versionNode) (hurry func(), done <-chan error) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// Until the grace period has only the time for the requests in flight left.
	n.app.drain.balancer = time.Hour
	ended, over := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(over)
		ended <- n.app.Drain(ctx, n.server.Config, "a test")
	}()
	c.t.Cleanup(func() { cancel(); <-over; n.app = nil })
	return cancel, ended
}

// A load balancer sends requests to a node that stops until it has noticed, so the node
// says it first and goes on answering. What only a leader can do, the new one does.
func TestANodeThatStopsServesUntilLoadBalancersHaveNoticed(t *testing.T) {
	const shards = 2
	c, _ := startSharded(t, shards)
	leader := c.gather(shards)
	waiting := make(chan int, 1)
	go func() {
		status, _ := doJSON(t, context.Background(), http.MethodPost, leader.server.URL+pathClaim, fwdToken,
			map[string]any{keyCommands: []string{"NOTHING"}, fwdLease: 60, "waitSeconds": 30}, nil)
		waiting <- status
	}()
	began := time.Now()
	hurry, done := c.drainInBackground(leader)
	const draining = `{"error":"not_ready","message":"the node cannot serve its role now","status":"draining"}`
	waitReadiness(t, leader.server.URL, "/readyz", http.StatusServiceUnavailable, draining)
	waitReadiness(t, leader.server.URL, "/healthz", http.StatusServiceUnavailable, draining)
	if status, body := healthGet(t, leader.server.URL, "/livez"); status != http.StatusOK {
		t.Errorf("GET /livez = %d %s: an orchestrator would kill the node", status, body)
	}
	if status := <-waiting; status != http.StatusNoContent {
		t.Errorf("a claim that was waiting is answered %d, want 204", status)
	}
	wait.Until(t, wait.DefaultTimeout, "the node to lead no shard", func() bool { return leader.shardsLed() == 0 })
	heir := c.nodes[slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n != leader && n.shardsLed() > 0 })]
	wait.Until(t, wait.DefaultTimeout, "one node to have all shards", func() bool { return heir.shardsLed() == shards })

	req, err := http.NewRequest(http.MethodPost, leader.server.URL+pathTasks, strings.NewReader(`{"command":"RENDER","payload":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	resp, err := leader.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || !resp.Close {
		t.Errorf("a create on the node that stops: status %d, connection closed: %t; want 202 and true", resp.StatusCode, resp.Close)
	}
	if status, body := doJSON(t, context.Background(), http.MethodPost, leader.server.URL+pathClaim, fwdToken,
		map[string]any{keyCommands: []string{"RENDER"}, fwdLease: 60}, nil); status != http.StatusOK {
		t.Errorf("a claim on the node that stops: %d %s, want the task that the new leader has", status, body)
	}
	select {
	case err := <-done:
		t.Fatalf("the node has stopped already: %v", err)
	default:
	}
	hurry()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("the node has stopped after %s", took)
	}
	if resp, err := http.Get(leader.server.URL + "/livez"); err == nil {
		_ = resp.Body.Close()
		t.Error("the node still serves HTTP")
	}
}

// Nobody can take over from a node without a quorum, and nobody can take its requests.
// It stops at once, like one that is alone.
func TestANodeWithoutAQuorumStopsAtOnce(t *testing.T) {
	c, _ := startSharded(t, 2)
	last := c.gather(2)
	for _, n := range c.nodes {
		if n != last {
			n.stop()
		}
	}
	began := time.Now()
	c.drain(last)
	if took := time.Since(began); took > balancerTime {
		t.Errorf("it took %s", took)
	}
}

// A backup lasts for as long as its client reads, so a node that stops breaks it off, on
// its own or on the way from the leader. The client sees that it does not have all of it.
// The record of the backup gets its end while the node still leads.
func TestAStopBreaksABackupOff(t *testing.T) {
	parallelCluster(t)
	c, leader, follower := newLedCluster(t, 2)
	fill(t, leader, 40<<20)
	other := c.nodes[2]
	for _, tc := range []struct {
		name  string
		asked *versionNode
	}{{"that it passes on", follower}, {"that it takes", leader}} {
		t.Run(tc.name, func(t *testing.T) {
			resp := askForBackup(t, tc.asked)
			read := make([]byte, 1<<20)
			if _, err := io.ReadFull(resp.body, read); resp.status != http.StatusOK || err != nil {
				t.Fatalf("the backup begins with %d and %v", resp.status, err)
			}
			tc.asked.app.drain.balancer = 0
			began := time.Now()
			c.drain(tc.asked)
			if took := time.Since(began); took > actionTime {
				t.Errorf("the node stopped after %s, and nobody reads the backup", took)
			}
			if _, err := archive.Verify(t.Context(), io.MultiReader(bytes.NewReader(read), resp.body)); err == nil {
				t.Error("the client takes a part of the backup for all of it")
			}
			var records []audit.Record
			if !wait.Poll(wait.DefaultTimeout, func() bool {
				records = backupRecords(t, other)
				return len(records) > 0 && records[0].RequestID == resp.requestID && records[0].Outcome == audit.Partial
			}) {
				t.Errorf("the next leader has %+v, want the request %s as %s", records, resp.requestID, audit.Partial)
			}
			c.comeBack(tc.asked, c.configured(tc.asked, nil))
		})
	}
}
