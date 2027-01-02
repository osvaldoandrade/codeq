package cluster

import (
	"bytes"
	"encoding/json"
	"fmt"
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
//
// The node goes on for balancerTime. On a busy machine that can be over before everything
// was asked, and then nobody knows what the node would have answered. It is asked again.
func TestANodeThatStopsServesUntilLoadBalancersHaveNoticed(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	c, sharded := startSharded(t, shards)
	for range 5 {
		leader := gather(c, shards)
		began := time.Now()
		problems := stopAndAsk(c, leader, shards)
		if len(problems) > 0 && time.Since(began) > balancerTime {
			t.Logf("the node was asked for longer than it goes on: %q", problems)
			leader.Stop()
			comeBack(c, leader, sharded)
			continue
		}
		for _, problem := range problems {
			t.Error(problem)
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
		return
	}
	t.Fatalf("this machine never asks everything within %s", balancerTime)
}

// stopAndAsk gives a node the signal to stop, asks it for everything that it still has to
// answer, and returns what was wrong.
func stopAndAsk(c *suite.Cluster, leader *suite.Member, shards int) (problems []string) {
	wrong := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	client := &http.Client{Timeout: 2 * suite.Patience}
	// It does not fail the test, because the node may be gone.
	ask := func(method, url, body string) (status int, answer string, last bool) {
		req, err := http.NewRequestWithContext(c.T.Context(), method, url, strings.NewReader(body))
		if err != nil {
			return 0, err.Error(), false
		}
		req.Header.Set("Authorization", "Bearer dev-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error(), false
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return 0, err.Error(), false
		}
		return resp.StatusCode, string(raw), resp.Close
	}

	waiting := make(chan string, 1)
	go func() {
		status, body, _ := ask(http.MethodPost, leader.URL()+"/v1/codeq/tasks/claim", `{"commands":["NOTHING"],"leaseSeconds":60,"waitSeconds":30}`)
		waiting <- strings.TrimSpace(fmt.Sprintf("%d %s", status, body))
	}()
	leader.Send(syscall.SIGTERM)
	const draining = `{"error":"not_ready","message":"the node cannot serve its role now","status":"draining"}`
	for _, path := range []string{"/readyz", "/healthz"} {
		var status int
		var body string
		if !wait.Poll(balancerTime, func() bool {
			status, body, _ = ask(http.MethodGet, leader.URL()+path, "")
			return status == http.StatusServiceUnavailable && body == draining
		}) {
			wrong("GET %s = %d %s, want 503 %s", path, status, body, draining)
		}
	}
	if status, body, _ := ask(http.MethodGet, leader.URL()+"/livez", ""); status != http.StatusOK {
		wrong("GET /livez = %d %s: an orchestrator would kill the node", status, body)
	}
	if answer := <-waiting; answer != "204" {
		wrong("a claim that was waiting is answered %s, want 204", answer)
	}
	if !wait.Poll(suite.Patience, func() bool {
		return shardsLed(leader) == 0 && slices.ContainsFunc(c.Nodes, func(n *suite.Member) bool { return n != leader && shardsLed(n) == shards })
	}) {
		wrong("no other node has got all shards")
	}
	if status, body, last := ask(http.MethodPost, "http://"+leader.Address+"/v1/codeq/tasks", `{"command":"RENDER","payload":{}}`); status != http.StatusAccepted || !last {
		wrong("a create on the node that stops: %d %s, connection closed: %t; want 202 and true", status, body, last)
	}
	if status, body, _ := ask(http.MethodPost, leader.URL()+"/v1/codeq/tasks/claim", `{"commands":["RENDER"],"leaseSeconds":60}`); status != http.StatusOK {
		wrong("a claim on the node that stops: %d %s, want the task that the new leader has", status, body)
	}
	return problems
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
