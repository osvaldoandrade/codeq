package server

import (
	"context"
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

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	// gatherSoon is the wait of a node before it hands a shard over, in these tests.
	gatherSoon    = 300 * time.Millisecond
	gatherTimeout = 30 * time.Second
	gatherShards  = 4
)

func startGatheringCluster(t *testing.T, change func(*fwdOptions)) *fwdCluster {
	t.Helper()
	opts := fwdOptions{shards: gatherShards, httpPeers: true, base: staticForwardConfig}
	opts.app = []ApplicationOption{func(app *Application) error { app.gatherAfter = gatherSoon; return nil }}
	if change != nil {
		change(&opts)
	}
	return startForwardCluster(t, opts)
}

// lead makes a node the leader of a shard, whoever leads it.
func (c *fwdCluster) lead(shard, node int) {
	c.t.Helper()
	wait.Until(c.t, gatherTimeout, fmt.Sprintf("%s to lead shard %d", c.nodes[node].id, shard), func() bool {
		for _, n := range c.nodes {
			group := n.app.RaftGroups[shard]
			if n.closed.Load() || !group.IsLeader() {
				continue
			}
			if n == c.nodes[node] {
				return true
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := group.(*raftpkg.DB).TransferLeadership(ctx, c.nodes[node].id)
			cancel()
			return err == nil
		}
		return false
	})
}

// waitTogether waits until a node leads every shard and all nodes know it.
func (c *fwdCluster) waitTogether(node int) {
	c.t.Helper()
	if got := c.waitLeaderOfAll(gatherTimeout); got != node {
		c.t.Fatalf("%s leads every shard, want %s", c.nodes[got].id, c.nodes[node].id)
	}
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

func (c *fwdCluster) createNamed(node int, id string) {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1, fwdTaskID: id}, nil)
	c.expect(r, http.StatusAccepted, "", "create "+id+" on "+c.nodes[node].id)
}

// After a failover the new leaders are often on different nodes. A worker that stays
// with one node gets the tasks of every shard again once one node leads them all.
func TestOneNodeLeadsEveryShardAfterAFailover(t *testing.T) {
	c := startGatheringCluster(t, nil)
	first := c.waitLeaderOfAll(gatherTimeout)
	moved := handovers(t, membersapp.HandedOver)
	left, _ := c.stopLeaderOfAll(first)
	// The elections may have chosen the same node every time.
	for shard, node := range []int{left[0], left[1], left[0], left[1]} {
		c.lead(shard, node)
	}
	c.waitTogether(left[0])
	if handovers(t, membersapp.HandedOver) == moved {
		t.Error("the metric has not counted a handover")
	}
	for _, node := range left {
		want := oneForEachShard("on-" + c.nodes[node].id)
		for _, id := range want {
			c.createNamed(node, id)
		}
		for range want {
			r := c.claim(node, fwdToken, 5)
			c.expect(r, http.StatusOK, "", "a claim on "+c.nodes[node].id)
			i := slices.Index(want, r.body[keyID].(string))
			if i < 0 {
				t.Fatalf("claimed %v, want one of %q", r.body[keyID], want)
			}
			want = slices.Delete(want, i, i+1)
		}
	}
}

// A claim that waits on a node, for one task or for a batch, goes along when the node
// hands over its last shard. The new leader answers it, in the time that is left of its
// wait.
func TestAWaitingClaimFollowsItsShards(t *testing.T) {
	c := startGatheringCluster(t, nil)
	first := c.waitLeaderOfAll(gatherTimeout)
	next := c.others(first)[0]

	before := claimAttempts(t)
	const patience = 5
	const batchCommand = "FOR_THE_BATCH"
	answer, batch, nothing := make(chan fwdResp, 1), make(chan fwdResp, 1), make(chan time.Duration, 1)
	go func() { answer <- c.claim(first, fwdToken, 30) }()
	go func() {
		batch <- c.call(first, http.MethodPost, pathClaim+"/batch", fwdToken, map[string]any{keyCommands: []string{batchCommand}, "count": 5, "waitSeconds": 30}, nil)
	}()
	go func() {
		began := time.Now()
		r := c.call(first, http.MethodPost, pathClaim, fwdToken, map[string]any{keyCommands: []string{"NOBODY_SENDS_THIS"}, "waitSeconds": patience}, nil)
		if r.status != http.StatusNoContent {
			t.Errorf("a claim for nothing got %d %s", r.status, r.raw)
		}
		nothing <- time.Since(began)
	}()
	waitForIdleClaims(t, before, 3)

	c.lead(0, next)
	c.waitTogether(next)
	created := time.Now()
	id, inBatch := c.create(next, fwdToken, fwdCommand), c.create(next, fwdToken, batchCommand)
	r := <-answer
	c.expect(r, http.StatusOK, "", "the claim that waited")
	if r.body[keyID] != id {
		t.Fatalf("claimed %v, want %s", r.body[keyID], id)
	}
	r = <-batch
	c.expect(r, http.StatusOK, "", "the batch claim that waited")
	if tasks, _ := r.body["tasks"].([]any); len(tasks) != 1 || tasks[0].(map[string]any)[keyID] != inBatch {
		t.Fatalf("the batch has %v, want %s", r.body["tasks"], inBatch)
	}
	// Without the new leader the claim would look again only after wakeupFallback.
	if took := time.Since(created); took > wakeupFallback/2 {
		t.Errorf("the claim got its task after %s", took)
	}
	if took := <-nothing; took < patience*time.Second-time.Second || took > patience*time.Second+wakeupFallback/2 {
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
	const repeats = 5
	c := startGatheringCluster(t, nil)
	c.waitLeaderOfAll(gatherTimeout)
	var (
		mu       sync.Mutex
		accepted = map[string]string{} // by idempotency key
		refused  = map[string]int{}    // by what was asked for, status and error
		creators sync.WaitGroup
	)
	// send creates a task and returns its ID, or "" when the server refuses twice.
	send := func(node int, key, what string) string {
		body := map[string]any{keyCommand: fwdCommand, keyPayload: 1, keyIdempotency: key}
		r := c.call(node, http.MethodPost, pathTasks, fwdToken, body, nil)
		if r.status != http.StatusAccepted {
			mu.Lock()
			refused[fmt.Sprintf("%s: %d %v", what, r.status, r.body["error"])]++
			mu.Unlock()
			// The server says how long to wait.
			seconds, _ := strconv.Atoi(r.header.Get(fwdRetryAfter))
			time.Sleep(time.Duration(seconds) * time.Second)
			r = c.call(node, http.MethodPost, pathTasks, fwdToken, body, nil)
		}
		if r.status != http.StatusAccepted {
			t.Errorf("the %s %s fails twice: %d %s", what, key, r.status, r.raw)
			return ""
		}
		id, _ := r.body[keyID].(string)
		return id
	}
	stop := make(chan struct{})
	for node := range c.nodes {
		creators.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				key := fmt.Sprintf("%s-%d", c.nodes[node].id, i)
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
	// The first shard goes from node to node, and the others follow it.
	leader := 0
	for round := range 6 {
		leader = round % len(c.nodes)
		c.lead(0, leader)
		c.waitTogether(leader)
	}
	close(stop)
	creators.Wait()
	t.Logf("%d tasks, refused at first: %v", len(accepted), refused)
	for answer := range refused {
		if strings.HasPrefix(answer, "repeat") && answer != "repeat: 503 "+fwdUnavailable {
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
		r := c.call(leader, http.MethodGet, pathAdmin+"/queues/"+fwdCommand+"/tasks?state=ready&limit=500&cursor="+url.QueryEscape(cursor), fwdToken, nil, nil)
		c.expect(r, http.StatusOK, "", "list the queue")
		for _, task := range r.body[keyTasks].([]any) {
			id := task.(map[string]any)[keyID].(string)
			if !want[id] {
				t.Fatalf("task %s is there twice, or nobody knows of it", id)
			}
			delete(want, id)
		}
		if cursor, _ = r.body["nextCursor"].(string); cursor == "" {
			break
		}
	}
	if len(want) != 0 {
		t.Errorf("%d accepted tasks are lost", len(want))
	}
}

// A node that shuts down says so on /readyz. It gets no shard, although it still
// leads the first one, and gets them as soon as it is ready again.
func TestADrainingNodeGetsNoShard(t *testing.T) {
	c := startGatheringCluster(t, nil)
	first := c.waitLeaderOfAll(gatherTimeout)
	other := c.others(first)[0]
	c.nodes[first].app.Readiness.SetDraining(true)
	c.lead(1, other)
	before := handovers(t, membersapp.HandoverWaits)
	wait.Until(t, gatherTimeout, "the shard to be due twice", func() bool { return handovers(t, membersapp.HandoverWaits) >= before+2 })
	if !c.nodes[other].app.RaftGroups[1].IsLeader() {
		t.Fatal("a draining node got the shard")
	}
	c.nodes[first].app.Readiness.SetDraining(false)
	c.waitTogether(first)
}

// A cluster without the HTTP addresses of its nodes keeps its leaders together too.
// With the setting off they stay where they are.
func TestKeepLeadersTogetherIsASetting(t *testing.T) {
	t.Run("without HTTP addresses", func(t *testing.T) {
		c := startGatheringCluster(t, func(opts *fwdOptions) { opts.httpPeers = false })
		first := c.waitLeaderOfAll(gatherTimeout)
		c.lead(2, c.others(first)[0])
		c.waitTogether(first)
	})
	t.Run("off", func(t *testing.T) {
		off := false
		c := startGatheringCluster(t, func(opts *fwdOptions) {
			opts.raft = func(cfg *config.RaftConfig) { cfg.KeepLeadersTogether = &off }
		})
		first := c.waitLeaderOfAll(gatherTimeout)
		other := c.others(first)[0]
		c.lead(2, other)
		if wait.Poll(gatherSoon+3*time.Second, func() bool { return !c.nodes[other].app.RaftGroups[2].IsLeader() }) {
			t.Fatal("the shard has moved")
		}
	})
}
