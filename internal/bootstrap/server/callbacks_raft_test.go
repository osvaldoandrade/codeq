package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// callbackCluster is a cluster of three nodes that tries each callback as often as
// given, and a receiver that refuses them for now.
type callbackCluster struct {
	*fwdCluster
	links raftLinks
	hook  *eventReceiver
}

func startCallbackCluster(t *testing.T, shards, attempts int) *callbackCluster {
	t.Helper()
	c := &callbackCluster{links: raftLinks{}, hook: newEventReceiver(t, http.StatusServiceUnavailable)}
	c.fwdCluster = startForwardCluster(t, fwdOptions{
		shards: shards, httpPeers: true,
		base: func(t *testing.T) *config.Config {
			t.Helper()
			cfg := staticForwardConfig(t)
			tellsReceivers(attempts)(cfg)
			return cfg
		},
		raft: func(cfg *config.RaftConfig) { c.links.join(t, cfg) },
	})
	// A node that stops waits for the answers of the others.
	t.Cleanup(c.links.heal)
	c.waitClusterVersion(clusterversion.Build().Max)
	return c
}

// finish completes a task with this webhook through a node, and returns its ID.
func (c *callbackCluster) finish(node int, command, webhook string) string {
	c.t.Helper()
	created := c.call(node, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: webhook}, nil)
	c.expect(created, http.StatusAccepted, "", "create")
	id := c.take(node, command)
	if id == "" || id != created.body[keyID] {
		c.t.Fatalf("claimed %q after the create of %v", id, created.body[keyID])
	}
	c.complete(node, id)
	return id
}

// owe completes n tasks through a node and returns the first callback that the
// receiver has refused for each of them, by the ID of the task.
func (c *callbackCluster) owe(node, n int, command string) map[string]arrival {
	c.t.Helper()
	refused := map[string]arrival{}
	for range n {
		refused[c.finish(node, command, c.hook.url)] = arrival{}
	}
	for id := range refused {
		refused[id] = c.hook.wait(c.t, id, 1)[0]
	}
	return refused
}

// expectAccepted waits until the receiver has accepted the callback of each task,
// and compares it with the one that it has refused. It may have accepted one twice.
func (c *callbackCluster) expectAccepted(refused map[string]arrival) {
	c.t.Helper()
	for id, first := range refused {
		wait.Until(c.t, time.Minute, "the callback of "+id+" to be accepted", func() bool { return len(accepted(c.hook.of(id))) > 0 })
		for _, call := range c.hook.of(id) {
			if call.eventID() != first.eventID() || call.raw != first.raw {
				c.t.Errorf("the receiver got %s:\n%s\nand first %s:\n%s", call.eventID(), call.raw, first.eventID(), first.raw)
			}
		}
	}
}

// expectNoneLeft waits until a node knows of no callback that has not arrived.
func (c *callbackCluster) expectNoneLeft(node int) {
	c.t.Helper()
	wait.Until(c.t, time.Minute, c.nodes[node].id+" to know that all callbacks have arrived", func() bool {
		return len(c.listed(node, callback.StatePending))+len(c.listed(node, callback.StateFailed)) == 0
	})
}

func (c *callbackCluster) listed(node int, state callback.State) []any {
	c.t.Helper()
	r := c.call(node, http.MethodGet, pathCallbacks+"?state="+string(state), fwdToken, nil, nil)
	c.expect(r, http.StatusOK, "", string(state)+" callbacks on "+c.nodes[node].id)
	all, _ := r.body["callbacks"].([]any)
	return all
}

// crash stops the leader of all shards, which can tell the others nothing on its way
// out, and returns those once they know who leads next.
func (c *callbackCluster) crash(leader int) (left []int) {
	c.t.Helper()
	c.links.cut(c.nodes[leader].id)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.nodes[leader].stop() // it waits for the answers of the others
	}()
	c.t.Cleanup(func() {
		c.links.heal()
		<-stopped
	})
	wait.Until(c.t, wakeupTimeout, "the leader to stop", c.nodes[leader].closed.Load)
	left, _ = c.stopLeaderOfAll(leader)
	return left
}

// drain stops a node as a signal does, and returns how long that took. ctx ends with
// the second signal.
func (c *callbackCluster) drain(ctx context.Context, node int) time.Duration {
	c.t.Helper()
	n, began := c.nodes[node], time.Now()
	n.app.drain.balancer = 0
	if err := n.app.Drain(ctx, n.server.Config, "a test"); err != nil {
		c.t.Errorf("%s: %v", n.id, err)
	}
	n.closed.Store(true)
	n.server.Close()
	return time.Since(began)
}

// cut makes everything that a node and the others send to each other go nowhere.
func (l raftLinks) cut(node string) {
	for from, links := range l {
		for to, link := range links {
			if from == node || to == node {
				link.Block(chaos.Up)
				link.Block(chaos.Down)
			}
		}
	}
}

func (l raftLinks) heal() {
	l.each(func(_ string, link *chaos.Proxy) { link.Heal() })
}

// TestTheNextLeaderDeliversWhatIsOwed: the leader of all shards disappears while it
// owes callbacks that their receiver has refused so far. Whoever leads a shard next
// finds those of its tasks and delivers the same events.
func TestTheNextLeaderDeliversWhatIsOwed(t *testing.T) {
	c := startCallbackCluster(t, 2, noLimit)
	leader := c.waitLeaderOfAll(20 * time.Second)
	refused := c.owe(leader, 8, "event-of-a-lost-leader")

	left := c.crash(leader)
	c.hook.answer(http.StatusNoContent)
	c.expectAccepted(refused)
	for _, node := range left {
		c.expectNoneLeft(node)
	}
}

// TestCallbacksFollowTheLeadership: a leader loses its connection to the others and
// does not know at once that they have elected another one. Both may deliver a
// callback then, but not again and again. When it leads once more, it delivers what
// the other one owes.
func TestCallbacksFollowTheLeadership(t *testing.T) {
	const command = "event-of-two-leaders"
	c := startCallbackCluster(t, 1, noLimit)
	first := c.waitLeaderOfAll(20 * time.Second)
	refused := c.owe(first, 6, command)

	c.links.cut(c.nodes[first].id)
	c.hook.answer(http.StatusNoContent)
	c.expectAccepted(refused)
	second := -1
	wait.Until(t, 20*time.Second, "another node to lead alone", func() bool {
		for _, node := range c.others(first) {
			if c.nodes[node].app.RaftGroups[0].IsLeader() {
				second = node
			}
		}
		return second >= 0 && !c.nodes[first].app.RaftGroups[0].IsLeader()
	})
	c.expectNoneLeft(second)
	c.links.heal()
	c.expectNoneLeft(first)

	c.hook.answer(http.StatusServiceUnavailable)
	more := c.owe(c.waitLeaderOfAll(20*time.Second), 6, command)
	c.links.lead(c.fwdCluster, first)
	c.hook.answer(http.StatusNoContent)
	c.expectAccepted(more)
	c.expectNoneLeft(first)
	for id := range refused {
		if times := len(accepted(c.hook.of(id))); times > 2 {
			t.Errorf("the receiver has accepted the callback of %s %d times", id, times)
		}
	}
}

// TestAStopWithCallbacksOnTheirWay: the leader is told to stop while it sends some.
// One that arrives within the next seconds counts, because the node still leads and can
// store that. One that does not is cut short, and the next leader sends the same event.
// After a second signal the node waits for no receiver.
func TestAStopWithCallbacksOnTheirWay(t *testing.T) {
	const command = "event-of-a-node-that-stops"
	c := startCallbackCluster(t, 1, noLimit)
	leader := c.waitLeaderOfAll(20 * time.Second)
	stops := c.nodes[leader].app.drain.rt.bgCtx
	c.hook.answer(http.StatusNoContent)
	var asked sync.Map
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		answer := httptest.NewRecorder()
		c.hook.ServeHTTP(answer, req)
		if _, again := asked.LoadOrStore(req.URL.Path, true); req.URL.Path == "/late" {
			<-stops.Done()
		} else if !again {
			<-req.Context().Done() // the node has cut the connection
			return
		}
		w.WriteHeader(answer.Code)
	}))
	t.Cleanup(receiver.Close)

	late, silent := c.finish(leader, command, receiver.URL+"/late"), c.finish(leader, command, receiver.URL+"/silent")
	c.hook.wait(t, late, 1)
	c.hook.wait(t, silent, 1)
	if took := c.drain(context.Background(), leader); took > webhookTimeout*2/3 {
		t.Errorf("the node stopped after %s, and the receiver does not answer", took)
	}
	calls := c.hook.wait(t, silent, 2)
	if first, again := calls[0], calls[1]; again.eventID() != first.eventID() || again.raw != first.raw || again.attempt() != 1 {
		t.Errorf("the next leader sent %s as attempt %d:\n%s\nand the one before %s:\n%s", again.eventID(), again.attempt(), again.raw, first.eventID(), first.raw)
	}
	next := c.waitLeaderOfAll(20 * time.Second)
	for _, node := range c.others(leader) {
		c.expectNoneLeft(node)
	}
	if n := len(c.hook.of(late)); n != 1 {
		t.Errorf("the callback that arrived during the stop was sent %d times", n)
	}

	c.hook.wait(t, c.finish(next, command, receiver.URL+"/silent-too"), 1)
	hurried, signal := context.WithCancel(context.Background())
	signal()
	if took := c.drain(hurried, next); took > hurryTime {
		t.Errorf("the node stopped %s after the second signal", took)
	}
}

// TestRedeliverThroughAFollower: a node that does not lead lists the callbacks that
// were given up from its own store, and passes on the request to send one again.
func TestRedeliverThroughAFollower(t *testing.T) {
	c := startCallbackCluster(t, 1, 1)
	leader := c.waitLeaderOfAll(20 * time.Second)
	refused := c.owe(leader, 2, "event-through-a-follower")
	follower := c.others(leader)[0]
	wait.Until(t, wakeupTimeout, "a follower to know what was given up", func() bool {
		return len(c.listed(follower, callback.StateFailed)) == len(refused)
	})

	c.hook.answer(http.StatusNoContent)
	for id, first := range refused {
		r := c.call(follower, http.MethodPost, pathCallbacks+"/"+first.eventID()+"/redeliver", fwdToken, nil, nil)
		c.expect(r, http.StatusAccepted, "", "redeliver through a follower")
		if last := c.hook.wait(t, id, 2)[1]; last.attempt() != 2 {
			t.Errorf("the redelivery of %s is attempt %d", id, last.attempt())
		}
	}
	c.expectAccepted(refused)
	c.expectNoneLeft(follower)
}
