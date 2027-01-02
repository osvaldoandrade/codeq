package callbacks

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/chaos"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// callbackCluster is a cluster of three nodes that tries each callback as often as
// given, and a receiver that refuses them for now.
type callbackCluster struct {
	*suite.Trio
	links suite.RaftLinks
	hook  *suite.EventReceiver
}

func startCallbackCluster(t *testing.T, shards, attempts int) *callbackCluster {
	t.Helper()
	c := &callbackCluster{links: suite.RaftLinks{}, hook: suite.NewEventReceiver(t, http.StatusServiceUnavailable)}
	c.Trio = suite.StartTrio(t, suite.TrioOptions{
		Shards: shards, HTTPPeers: true,
		Base: func(t *testing.T) *node.Settings {
			t.Helper()
			cfg := suite.OneToken(t)
			suite.TellsReceivers(attempts)(cfg)
			return cfg
		},
		Raft: func(cfg *node.RaftSettings) { c.links.Join(t, cfg) },
	})
	// A node that stops waits for the answers of the others.
	t.Cleanup(func() { heal(c.links) })
	c.WaitFormed()
	return c
}

// finish completes a task with this webhook through a node, and returns its ID.
func (c *callbackCluster) finish(node int, command, webhook string) string {
	c.T.Helper()
	created := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": command, "payload": 1, "webhook": webhook}, nil)
	c.Expect(created, http.StatusAccepted, "", "create")
	id := c.Take(node, command)
	if id == "" || id != created.Body["id"] {
		c.T.Fatalf("claimed %q after the create of %v", id, created.Body["id"])
	}
	c.Complete(node, id)
	return id
}

// owe completes n tasks through a node and returns the first callback that the
// receiver has refused for each of them, by the ID of the task.
func (c *callbackCluster) owe(node, n int, command string) map[string]suite.Arrival {
	c.T.Helper()
	refused := map[string]suite.Arrival{}
	for range n {
		refused[c.finish(node, command, c.hook.Url)] = suite.Arrival{}
	}
	for id := range refused {
		refused[id] = c.hook.Wait(c.T, id, 1)[0]
	}
	return refused
}

// expectAccepted waits until the receiver has accepted the callback of each task,
// and compares it with the one that it has refused. It may have accepted one twice.
func (c *callbackCluster) expectAccepted(refused map[string]suite.Arrival) {
	c.T.Helper()
	for id, first := range refused {
		wait.Until(c.T, time.Minute, "the callback of "+id+" to be accepted", func() bool { return len(accepted(c.hook.Of(id))) > 0 })
		for _, call := range c.hook.Of(id) {
			if eventID(call) != eventID(first) || call.Raw != first.Raw {
				c.T.Errorf("the receiver got %s:\n%s\nand first %s:\n%s", eventID(call), call.Raw, eventID(first), first.Raw)
			}
		}
	}
}

// expectNoneLeft waits until a node knows of no callback that has not arrived.
func (c *callbackCluster) expectNoneLeft(node int) {
	c.T.Helper()
	wait.Until(c.T, time.Minute, c.Nodes[node].ID+" to know that all callbacks have arrived", func() bool {
		return len(c.listed(node, "pending"))+len(c.listed(node, "failed")) == 0
	})
}

func (c *callbackCluster) listed(node int, state string) []any {
	c.T.Helper()
	r := c.Call(node, http.MethodGet, "/v1/codeq/admin/callbacks?state="+string(state), "dev-token", nil, nil)
	c.Expect(r, http.StatusOK, "", string(state)+" callbacks on "+c.Nodes[node].ID)
	all, _ := r.Body["callbacks"].([]any)
	return all
}

// crash kills the leader of all shards, which can tell the others nothing on its way
// out, and returns those once they know who leads next.
func (c *callbackCluster) crash(leader int) (left []int) {
	c.T.Helper()
	c.Nodes[leader].Crash()
	left, _ = c.StopLeaderOfAll(leader)
	return left
}

const (
	// balancerTime is how long a node goes on for the load balancers once it is told to stop.
	balancerTime = 5 * time.Second
	// webhookTimeout is how long a server waits for a receiver.
	webhookTimeout = 15 * time.Second
	// hurryTime is the most that a node takes after the second signal: two seconds to cut
	// short what is under way, two to close its stores, and one for a busy machine.
	hurryTime = 5 * time.Second
)

// cut makes everything that a node and the others send to each other go nowhere.
func cut(l suite.RaftLinks, node string) {
	for from, links := range l {
		for to, link := range links {
			if from == node || to == node {
				link.Block(0)
				link.Block(1)
			}
		}
	}
}

func heal(l suite.RaftLinks) {
	l.Each(func(_ string, link *chaos.Proxy) { link.Heal() })
}

// TestTheNextLeaderDeliversWhatIsOwed: the leader of all shards disappears while it
// owes callbacks that their receiver has refused so far. Whoever leads a shard next
// finds those of its tasks and delivers the same events.
func TestTheNextLeaderDeliversWhatIsOwed(t *testing.T) {
	t.Parallel()
	c := startCallbackCluster(t, 2, suite.NoLimit)
	leader := c.WaitLeaderOfAll(20 * time.Second)
	refused := c.owe(leader, 8, "event-of-a-lost-leader")

	left := c.crash(leader)
	c.hook.Answer(http.StatusNoContent)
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
	t.Parallel()
	const command = "event-of-two-leaders"
	c := startCallbackCluster(t, 1, suite.NoLimit)
	first := c.WaitLeaderOfAll(20 * time.Second)
	refused := c.owe(first, 6, command)

	cut(c.links, c.Nodes[first].ID)
	c.hook.Answer(http.StatusNoContent)
	c.expectAccepted(refused)
	second := -1
	wait.Until(t, 20*time.Second, "another node to lead alone", func() bool {
		for _, node := range c.Others(first) {
			if c.Nodes[node].Groups()[0].IsLeader() {
				second = node
			}
		}
		return second >= 0 && !c.Nodes[first].Groups()[0].IsLeader()
	})
	c.expectNoneLeft(second)
	heal(c.links)
	c.expectNoneLeft(first)

	c.hook.Answer(http.StatusServiceUnavailable)
	more := c.owe(c.WaitLeaderOfAll(20*time.Second), 6, command)
	c.links.Lead(c.Trio, first)
	c.hook.Answer(http.StatusNoContent)
	c.expectAccepted(more)
	c.expectNoneLeft(first)
	for id := range refused {
		if times := len(accepted(c.hook.Of(id))); times > 2 {
			t.Errorf("the receiver has accepted the callback of %s %d times", id, times)
		}
	}
}

// TestAStopWithCallbacksOnTheirWay: the leader is told to stop while it sends some.
// One that arrives within the next seconds counts, because the node still leads and can
// store that. One that does not is cut short, and the next leader sends the same event.
// After a second signal the node waits for no receiver.
func TestAStopWithCallbacksOnTheirWay(t *testing.T) {
	t.Parallel()
	const command = "event-of-a-node-that-stops"
	c := startCallbackCluster(t, 1, suite.NoLimit)
	leader := c.WaitLeaderOfAll(20 * time.Second)
	var signaled atomic.Bool
	c.hook.Answer(http.StatusNoContent)
	var asked sync.Map
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		answer := httptest.NewRecorder()
		c.hook.ServeHTTP(answer, req)
		if _, again := asked.LoadOrStore(req.URL.Path, true); req.URL.Path == "/late" {
			wait.Poll(suite.WakeupTimeout, signaled.Load)
		} else if !again {
			<-req.Context().Done() // the node has cut the connection
			return
		}
		w.WriteHeader(answer.Code)
	}))
	t.Cleanup(receiver.Close)

	late, silent := c.finish(leader, command, receiver.URL+"/late"), c.finish(leader, command, receiver.URL+"/silent")
	c.hook.Wait(t, late, 1)
	c.hook.Wait(t, silent, 1)
	began := time.Now()
	c.Nodes[leader].Send(syscall.SIGTERM)
	wait.Until(t, balancerTime, "the node to announce that it stops", func() bool { return !c.Nodes[leader].Ready() })
	signaled.Store(true)
	c.Nodes[leader].WaitLeft()
	if took := time.Since(began); took > balancerTime+webhookTimeout*2/3 {
		t.Errorf("the node stopped after %s, and the receiver does not answer", took)
	}
	calls := c.hook.Wait(t, silent, 2)
	if first, again := calls[0], calls[1]; eventID(again) != eventID(first) || again.Raw != first.Raw || attempt(again) != 1 {
		t.Errorf("the next leader sent %s as attempt %d:\n%s\nand the one before %s:\n%s", eventID(again), attempt(again), again.Raw, eventID(first), first.Raw)
	}
	next := c.WaitLeaderOfAll(20 * time.Second)
	for _, node := range c.Others(leader) {
		c.expectNoneLeft(node)
	}
	if n := len(c.hook.Of(late)); n != 1 {
		t.Errorf("the callback that arrived during the stop was sent %d times", n)
	}

	c.hook.Wait(t, c.finish(next, command, receiver.URL+"/silent-too"), 1)
	began = time.Now()
	c.Nodes[next].Close() // with two signals
	if took := time.Since(began); took > hurryTime {
		t.Errorf("the node stopped %s after the second signal", took)
	}
}

// TestRedeliverThroughAFollower: a node that does not lead lists the callbacks that
// were given up from its own store, and passes on the request to send one again.
func TestRedeliverThroughAFollower(t *testing.T) {
	t.Parallel()
	c := startCallbackCluster(t, 1, 1)
	leader := c.WaitLeaderOfAll(20 * time.Second)
	refused := c.owe(leader, 2, "event-through-a-follower")
	follower := c.Others(leader)[0]
	wait.Until(t, suite.WakeupTimeout, "a follower to know what was given up", func() bool {
		return len(c.listed(follower, "failed")) == len(refused)
	})

	c.hook.Answer(http.StatusNoContent)
	for id, first := range refused {
		r := c.Call(follower, http.MethodPost, "/v1/codeq/admin/callbacks/"+eventID(first)+"/redeliver", "dev-token", nil, nil)
		c.Expect(r, http.StatusAccepted, "", "redeliver through a follower")
		if last := c.hook.Wait(t, id, 2)[1]; attempt(last) != 2 {
			t.Errorf("the redelivery of %s is attempt %d", id, attempt(last))
		}
	}
	c.expectAccepted(refused)
	c.expectNoneLeft(follower)
}
