package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// How long a server waits at most, when it stops, for load balancers to notice and for an
// action of an operator to end.
const balancerTime, actionTime = 5 * time.Second, 5 * time.Second

// drain stops a node with one signal, and it ends without an error.
func drain(n *suite.Member) { n.Node.Stop() }

// comeBack starts a node that was drained, at the address that it had.
func comeBack(c *suite.Cluster, n *suite.Member, change func(*node.Settings)) {
	c.T.Helper()
	c.Start(n, change)
	suite.WaitReadiness(c.T, n.URL(), "/readyz", http.StatusOK, allWell)
}

// gather makes one node the leader of every shard and returns it.
func gather(c *suite.Cluster, shards int) *suite.Member {
	c.T.Helper()
	var leader *suite.Member
	wait.Until(c.T, 60*time.Second, "one node to lead every shard", func() bool {
		for _, n := range c.Nodes {
			if n.Running() && shardsLed(n) == shards {
				leader = n
				return true
			}
			if n.Running() && n.Leads(0) {
				suite.DoJSON(c.T, c.T.Context(), http.MethodPost, n.URL()+"/v1/codeq/admin/cluster/transfer", "dev-token", map[string]string{"to": n.ID}, nil)
			}
		}
		return false
	})
	return leader
}

// startSharded starts a cluster in which one node leads every shard. changes edit the
// configuration of each node.
func startSharded(t *testing.T, shards int, changes ...func(*node.Settings)) (c *suite.Cluster, sharded func(*node.Settings)) {
	t.Helper()
	c = suite.NewCluster(t)
	sharded = func(cfg *node.Settings) {
		self := slices.IndexFunc(c.Nodes, func(n *suite.Member) bool { return n.ID == cfg.Raft.SelfID })
		cfg.PersistenceConfig = suite.Storage(c.Nodes[self].Dir, shards, false)
		cfg.ProducerAuthConfig = json.RawMessage(operatorAuth)
		for _, change := range changes {
			change(cfg)
		}
	}
	for _, i := range []int{1, 2, 0} {
		c.Start(c.Nodes[i], sharded)
	}
	c.WaitFormed()
	gather(c, shards)
	return c, sharded
}

// TestARollingRestartUnderLoad is what the drain is for. Every node of a cluster stops
// and comes back, one after the other, and each time it is the one that leads. A client
// repeats a create that has failed once, on another node, and that is always enough.
func TestARollingRestartUnderLoad(t *testing.T) {
	node.Parallel(t)
	const shards = 4
	c, sharded := startSharded(t, shards, lastingLead)
	load := startWorkload(t, c.Nodes...)
	for range c.Nodes {
		leader := gather(c, shards)
		load.measure()
		began := time.Now()
		drain(leader)
		took := time.Since(began)
		comeBack(c, leader, sharded)
		load.goesOn(t)
		t.Logf("%s led %d shards and stopped in %s; no create for %s", leader.ID, shards, took.Round(time.Millisecond), load.gap().Round(time.Millisecond))
	}
	if twice := load.failedTwice(); len(twice) > 0 {
		t.Errorf("%d creates have failed twice: %v", len(twice), twice[:min(5, len(twice))])
	}
	load.expectKept(t, c.Nodes[0])
}

// A load balancer sends requests to a node that stops until it has noticed, so the node
// says it first and goes on answering. What only a leader can do, the new one does.
func TestANodeThatStopsServesUntilLoadBalancersHaveNoticed(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	c, _ := startSharded(t, shards)
	leader := gather(c, shards)
	waiting := make(chan int, 1)
	go func() {
		status, _ := suite.DoJSON(t, context.Background(), http.MethodPost, leader.URL()+"/v1/codeq/tasks/claim", "dev-token",
			map[string]any{"commands": []string{"NOTHING"}, "leaseSeconds": 60, "waitSeconds": 30}, nil)
		waiting <- status
	}()
	began := time.Now()
	leader.Send(syscall.SIGTERM)
	const draining = `{"error":"not_ready","message":"the node cannot serve its role now","status":"draining"}`
	suite.WaitReadiness(t, leader.URL(), "/readyz", http.StatusServiceUnavailable, draining)
	suite.WaitReadiness(t, leader.URL(), "/healthz", http.StatusServiceUnavailable, draining)
	if status, body := suite.HealthGet(t, leader.URL(), "/livez"); status != http.StatusOK {
		t.Errorf("GET /livez = %d %s: an orchestrator would kill the node", status, body)
	}
	if status := <-waiting; status != http.StatusNoContent {
		t.Errorf("a claim that was waiting is answered %d, want 204", status)
	}
	wait.Until(t, suite.Patience, "the node to lead no shard", func() bool { return shardsLed(leader) == 0 })
	heir := c.Nodes[slices.IndexFunc(c.Nodes, func(n *suite.Member) bool { return n != leader && shardsLed(n) > 0 })]
	wait.Until(t, suite.Patience, "one node to have all shards", func() bool { return shardsLed(heir) == shards })

	req, err := http.NewRequest(http.MethodPost, "http://"+leader.Address+"/v1/codeq/tasks", strings.NewReader(`{"command":"RENDER","payload":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || !resp.Close {
		t.Errorf("a create on the node that stops: status %d, connection closed: %t; want 202 and true", resp.StatusCode, resp.Close)
	}
	if status, body := suite.DoJSON(t, context.Background(), http.MethodPost, leader.URL()+"/v1/codeq/tasks/claim", "dev-token",
		map[string]any{"commands": []string{"RENDER"}, "leaseSeconds": 60}, nil); status != http.StatusOK {
		t.Errorf("a claim on the node that stops: %d %s, want the task that the new leader has", status, body)
	}
	if !leader.Running() {
		t.Fatalf("the node has stopped already\n%s", leader.Log())
	}
	leader.Send(syscall.SIGTERM)
	if status := leader.Wait(); status != 0 {
		t.Fatalf("the node ends with %d\n%s", status, leader.Log())
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("the node has stopped after %s", took)
	}
	if resp, err := http.Get("http://" + leader.Address + "/livez"); err == nil {
		_ = resp.Body.Close()
		t.Error("the node still serves HTTP")
	}
}

// Nobody can take over from a node without a quorum, and nobody can take its requests.
// It stops at once, like one that is alone.
func TestANodeWithoutAQuorumStopsAtOnce(t *testing.T) {
	node.Parallel(t)
	c, _ := startSharded(t, 2)
	last := gather(c, 2)
	for _, n := range c.Nodes {
		if n != last {
			n.Stop()
		}
	}
	began := time.Now()
	drain(last)
	if took := time.Since(began); took > balancerTime {
		t.Errorf("it took %s", took)
	}
}

// A backup lasts for as long as its client reads, so a node that stops breaks it off, on
// its own or on the way from the leader. The client sees that it does not have all of it.
// The record of the backup gets its end while the node still leads.
func TestAStopBreaksABackupOff(t *testing.T) {
	node.Parallel(t)
	c, leader, follower := newLedCluster(t, 2)
	fill(t, leader, 40<<20)
	other := c.Nodes[2]
	for _, tc := range []struct {
		name  string
		asked *suite.Member
	}{{"that it passes on", follower}, {"that it takes", leader}} {
		t.Run(tc.name, func(t *testing.T) {
			resp := askForBackup(t, tc.asked)
			read := make([]byte, 1<<20)
			if _, err := io.ReadFull(resp.body, read); resp.status != http.StatusOK || err != nil {
				t.Fatalf("the backup begins with %d and %v", resp.status, err)
			}
			began := time.Now()
			drain(tc.asked)
			if took := time.Since(began); took > balancerTime+actionTime {
				t.Errorf("the node stopped after %s, and nobody reads the backup", took)
			}
			if err := verify(t, io.MultiReader(bytes.NewReader(read), resp.body)); err == nil {
				t.Error("the client takes a part of the backup for all of it")
			}
			var records []adminclient.AuditRecord
			if !wait.Poll(suite.Patience, func() bool {
				records = backupRecords(t, other)
				return len(records) > 0 && records[0].RequestID == resp.requestID && records[0].Outcome == "partial"
			}) {
				t.Errorf("the next leader has %+v, want the request %s as %s", records, resp.requestID, "partial")
			}
			comeBack(c.Cluster, tc.asked, c.configured(tc.asked, nil))
		})
	}
}
