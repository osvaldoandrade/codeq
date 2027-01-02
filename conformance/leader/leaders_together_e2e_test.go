package leader

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const gatherShards = 4

func startGatheringCluster(t *testing.T, change func(*suite.TrioOptions)) *suite.Trio {
	t.Helper()
	opts := suite.TrioOptions{Shards: gatherShards, HTTPPeers: true, Base: suite.OneOperator}
	if change != nil {
		change(&opts)
	}
	return suite.StartTrio(t, opts)
}

// gatherTime is enough for the nodes to bring their leaders together, if they do.
const gatherTime = 15 * time.Second

// leaderOf returns the node that leads a shard.
func leaderOf(c *suite.Trio, shard int) int {
	c.T.Helper()
	leader := -1
	wait.Until(c.T, wait.DefaultTimeout, "a leader", func() bool {
		leader = slices.IndexFunc(c.Nodes, func(n *suite.TrioNode) bool { return n.Running() && n.Leads(shard) })
		return leader >= 0
	})
	return leader
}

// oneForEachShard returns task IDs that belong to one shard each.
func oneForEachShard(prefix string) []string {
	ids := make([]string, gatherShards)
	for i, found := 0, 0; found < gatherShards; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		h := fnv.New64a()
		_, _ = h.Write([]byte(id))
		if shard := h.Sum64() % gatherShards; ids[shard] == "" {
			ids[shard] = id
			found++
		}
	}
	return ids
}

func createNamed(c *suite.Trio, node int, id string) {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1, "taskId": id}, nil)
	c.Expect(r, http.StatusAccepted, "", "create "+id+" on "+c.Nodes[node].ID)
}

// After a failover the new leaders are often on different nodes. A worker that stays
// with one node gets the tasks of every shard again once one node leads them all.
func TestOneNodeLeadsEveryShardAfterAFailover(t *testing.T) {
	node.Parallel(t)
	c := startGatheringCluster(t, nil)
	first := c.WaitLeaderOfAll(30 * time.Second)
	moved := func(nodes []int) (count float64) {
		for _, i := range nodes {
			count += c.Nodes[i].Metrics(handoversMetric).Total(handoversMetric, map[string]string{"outcome": "moved"})
		}
		return count
	}
	var already float64
	left := c.Scatter(first, func(others []int) { already = moved(others) })
	// The node with the first shard gets the others.
	c.WaitTogether(leaderOf(c, 0))
	// The node that has given a shard away counts it once the other one leads.
	if !wait.Poll(5*time.Second, func() bool { return moved(left) > already }) {
		t.Error("the metric has not counted a handover")
	}
	for _, node := range left {
		want := oneForEachShard("on-" + c.Nodes[node].ID)
		for _, id := range want {
			createNamed(c, node, id)
		}
		for range want {
			r := c.Claim(node, "dev-token", 5)
			c.Expect(r, http.StatusOK, "", "a claim on "+c.Nodes[node].ID)
			i := slices.Index(want, r.Body["id"].(string))
			if i < 0 {
				t.Fatalf("claimed %v, want one of %q", r.Body["id"], want)
			}
			want = slices.Delete(want, i, i+1)
		}
	}
}

// A claim that waits on a node, for one task or for a batch, goes along when the node
// hands over its last shard. The new leader answers it, in the time that is left of its
// wait.
func TestAWaitingClaimFollowsItsShards(t *testing.T) {
	node.Parallel(t)
	c := startGatheringCluster(t, nil)
	first := c.WaitLeaderOfAll(30 * time.Second)
	next := c.Others(first)[0]

	before := c.ClaimAttempts(t)
	const patience = 5
	const batchCommand = "FOR_THE_BATCH"
	answer, batch, nothing := make(chan suite.FwdResp, 1), make(chan suite.FwdResp, 1), make(chan time.Duration, 1)
	go func() { answer <- c.Claim(first, "dev-token", 30) }()
	go func() {
		batch <- c.Call(first, http.MethodPost, "/v1/codeq/tasks/claim/batch", "dev-token", map[string]any{"commands": []string{batchCommand}, "count": 5, "waitSeconds": 30}, nil)
	}()
	go func() {
		began := time.Now()
		r := c.Call(first, http.MethodPost, "/v1/codeq/tasks/claim", "dev-token", map[string]any{"commands": []string{"NOBODY_SENDS_THIS"}, "waitSeconds": patience}, nil)
		if r.Status != http.StatusNoContent {
			t.Errorf("a claim for nothing got %d %s", r.Status, r.Raw)
		}
		nothing <- time.Since(began)
	}()
	c.WaitForIdleClaims(t, before, 3)

	c.Transfer(first, next)
	created := time.Now()
	id, inBatch := c.Create(next, "dev-token", "GENERATE_MASTER"), c.Create(next, "dev-token", batchCommand)
	r := <-answer
	c.Expect(r, http.StatusOK, "", "the claim that waited")
	if r.Body["id"] != id {
		t.Fatalf("claimed %v, want %s", r.Body["id"], id)
	}
	r = <-batch
	c.Expect(r, http.StatusOK, "", "the batch claim that waited")
	if tasks, _ := r.Body["tasks"].([]any); len(tasks) != 1 || tasks[0].(map[string]any)["id"] != inBatch {
		t.Fatalf("the batch has %v, want %s", r.Body["tasks"], inBatch)
	}
	// Without the new leader the claim would look again only after wakeupFallback.
	if took := time.Since(created); took > suite.WakeupFallback/2 {
		t.Errorf("the claim got its task after %s", took)
	}
	if took := <-nothing; took < patience*time.Second-time.Second || took > patience*time.Second+suite.WakeupFallback/2 {
		t.Errorf("a wait of %d s took %s", patience, took)
	}
}

// Shards move while tasks are created on every node. A create that is refused in that
// moment works when it is repeated once, and every task is there once.
//
// Each create is sent again with its key. The server answers that one from its store,
// without a write. When the shard moves before the answer is out, nothing was written
// and the client has to hear so, not that nobody knows.
func TestNoTaskIsLostWhileShardsMove(t *testing.T) {
	node.Parallel(t)
	const repeats = 5
	c := startGatheringCluster(t, nil)
	leader := c.WaitLeaderOfAll(30 * time.Second)
	var (
		mu       sync.Mutex
		accepted = map[string]string{} // by idempotency key
		refused  = map[string]int{}    // by what was asked for, status and error
		creators sync.WaitGroup
	)
	// send creates a task and returns its ID, or "" when the server refuses twice.
	send := func(node int, key, what string) string {
		body := map[string]any{"command": "GENERATE_MASTER", "payload": 1, "idempotencyKey": key}
		r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", body, nil)
		if r.Status != http.StatusAccepted {
			mu.Lock()
			refused[fmt.Sprintf("%s: %d %v", what, r.Status, r.Body["error"])]++
			mu.Unlock()
			// The server says how long to wait.
			seconds, _ := strconv.Atoi(r.Header.Get("Retry-After"))
			time.Sleep(time.Duration(seconds) * time.Second)
			r = c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", body, nil)
		}
		if r.Status != http.StatusAccepted {
			t.Errorf("the %s %s fails twice: %d %s", what, key, r.Status, r.Raw)
			return ""
		}
		id, _ := r.Body["id"].(string)
		return id
	}
	stop := make(chan struct{})
	for node := range c.Nodes {
		creators.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				key := fmt.Sprintf("%s-%d", c.Nodes[node].ID, i)
				id := send(node, key, "create")
				for range repeats {
					if again := send(node, key, "repeat"); id == "" || again != id {
						t.Errorf("the task of %s is %q, and %q when it is asked for again", key, id, again)
						return
					}
				}
				mu.Lock()
				accepted[key] = id
				mu.Unlock()
			}
		})
	}
	for range 6 {
		next := (leader + 1) % len(c.Nodes)
		c.Transfer(leader, next)
		leader = next
	}
	close(stop)
	creators.Wait()
	t.Logf("%d tasks, refused at first: %v", len(accepted), refused)
	for answer := range refused {
		if strings.HasPrefix(answer, "repeat") && answer != "repeat: 503 leader_unavailable" {
			t.Errorf("%q, although nothing was written", answer)
		}
	}

	want := map[string]bool{}
	for key, id := range accepted {
		if want[id] {
			t.Errorf("two keys have the task %s, one of them is %s", id, key)
		}
		want[id] = true
	}
	for cursor := ""; ; {
		r := c.Call(leader, http.MethodGet, "/v1/codeq/admin/queues/GENERATE_MASTER/tasks?state=ready&limit=500&cursor="+url.QueryEscape(cursor), "dev-token", nil, nil)
		c.Expect(r, http.StatusOK, "", "list the queue")
		for _, task := range r.Body["tasks"].([]any) {
			id := task.(map[string]any)["id"].(string)
			if !want[id] {
				t.Fatalf("task %s is there twice, or nobody knows of it", id)
			}
			delete(want, id)
		}
		if cursor, _ = r.Body["nextCursor"].(string); cursor == "" {
			break
		}
	}
	if len(want) != 0 {
		t.Errorf("%d accepted tasks are lost", len(want))
	}
}

// A cluster without the HTTP addresses of its nodes keeps its leaders together too.
// With the setting off they stay where they are.
func TestKeepLeadersTogetherIsASetting(t *testing.T) {
	node.Parallel(t)
	t.Run("without HTTP addresses", func(t *testing.T) {
		c := startGatheringCluster(t, func(opts *suite.TrioOptions) { opts.HTTPPeers = false })
		first := c.WaitLeaderOfAll(30 * time.Second)
		c.Scatter(first)
		c.WaitTogether(leaderOf(c, 0))
	})
	t.Run("off", func(t *testing.T) {
		off := false
		c := startGatheringCluster(t, func(opts *suite.TrioOptions) {
			opts.Raft = func(cfg *node.RaftSettings) { cfg.KeepLeadersTogether = &off }
		})
		first := c.WaitLeaderOfAll(30 * time.Second)
		c.Scatter(first)
		before, _ := c.Settled()
		if wait.Poll(gatherTime, func() bool { after, known := c.Settled(); return known && !slices.Equal(before, after) }) {
			t.Fatal("a shard has moved")
		}
	})
}
