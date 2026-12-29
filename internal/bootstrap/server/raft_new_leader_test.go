package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// newLeaderSuite is a three-node cluster whose nodes can be stopped from
// applying what the leader commits, and one HTTP client for all requests.
type newLeaderSuite struct {
	nodes  []*raftTestNode
	apply  map[string]*applyBudget
	peers  map[string]string
	dir    string
	client *http.Client
	// raft changes the Raft settings of every node, if there is anything to change.
	raft []func(*config.RaftConfig)
}

// applyBudget lets a node's state machine apply so many entries and then
// holds it while the gate is closed.
type applyBudget struct {
	hold.Gate
	left atomic.Int64
	at   atomic.Uint64 // the newest entry it was asked about
}

func (b *applyBudget) spend(index uint64) {
	b.at.Store(index)
	if b.left.Add(-1) < 0 {
		b.Wait()
	}
}

// httpAnswer is the status and body of one request.
type httpAnswer struct {
	status int
	body   string
	err    error
}

func (a httpAnswer) task() (task struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
},
) {
	_ = json.Unmarshal([]byte(a.body), &task)
	return task
}

func startNewLeaderSuite(t *testing.T, raft ...func(*config.RaftConfig)) *newLeaderSuite {
	t.Helper()
	ports := pickThreeFreePorts(t)
	ids := []string{"node-1", "node-2", "node-3"}
	s := &newLeaderSuite{
		apply: map[string]*applyBudget{}, peers: map[string]string{}, dir: t.TempDir(),
		client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}, raft: raft,
	}
	for i, id := range ids {
		s.peers[id] = "127.0.0.1:" + ports[i]
		s.apply[id] = &applyBudget{}
	}
	raftBeforeApply = func(id string, index uint64) { s.apply[id].spend(index) }
	t.Cleanup(func() { raftBeforeApply = nil })
	for _, id := range ids {
		s.nodes = append(s.nodes, s.start(t, id))
	}
	t.Cleanup(func() {
		s.client.CloseIdleConnections()
		for _, n := range s.nodes {
			s.apply[n.id].Open()
			_ = n.shutdown()
		}
	})
	return s
}

// start starts a node over its own store, which outlives a shutdown.
func (s *newLeaderSuite) start(t *testing.T, id string) *raftTestNode {
	t.Helper()
	return startRaftNodeAt(t, filepath.Join(s.dir, id), id, s.peers, id == "node-1", false, s.raft...)
}

func (s *newLeaderSuite) call(n *raftTestNode, method, path, body string) httpAnswer {
	req, err := http.NewRequestWithContext(context.Background(), method, n.server.URL+"/v1/codeq"+path, strings.NewReader(body))
	if err != nil {
		return httpAnswer{err: err}
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return httpAnswer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return httpAnswer{status: resp.StatusCode, body: string(b), err: err}
}

func (s *newLeaderSuite) must(t *testing.T, n *raftTestNode, status int, method, path, body string) httpAnswer {
	t.Helper()
	got := s.call(n, method, path, body)
	if got.err != nil || got.status != status {
		t.Fatalf("%s %s on %s: %d %s (err=%v), want %d", method, path, n.id, got.status, got.body, got.err, status)
	}
	return got
}

// leader waits until exactly one running node leads and returns it with the
// other running nodes.
func (s *newLeaderSuite) leader(t *testing.T) (*raftTestNode, []*raftTestNode) {
	t.Helper()
	var leader *raftTestNode
	var others []*raftTestNode
	wait.Until(t, wait.DefaultTimeout, "a leader", func() bool {
		leader, others = nil, nil
		for _, n := range s.nodes {
			switch {
			case n.closed.Load():
			case leader == nil && n.app.RaftGroups[0].IsLeader():
				leader = n
			default:
				others = append(others, n)
			}
		}
		return leader != nil
	})
	return leader, others
}

// raise brings the cluster to the newest cluster version. It would not get there
// by itself: the nodes have no HTTP address to ask each other for their build.
func (s *newLeaderSuite) raise(t *testing.T) {
	t.Helper()
	newest := clusterversion.State{ID: "new-leader-suite", Version: clusterversion.Build().Max}
	wait.Until(t, wait.DefaultTimeout, "every node to be at the newest cluster version", func() bool {
		leader, _ := s.leader(t)
		group, _ := leader.app.RaftGroups[0].(*raftpkg.DB)
		if err := group.SetGuarded(newest.Encode(), group.LeadershipEpoch()); err != nil {
			return false
		}
		return !slices.ContainsFunc(s.nodes, func(n *raftTestNode) bool { return n.app.ClusterReport().Current != newest.Version })
	})
}

// TestRaftNewLeaderServesOnlyFromItsWholeLog sends writes over HTTP to a node
// at the moment it has won an election and has applied nothing of what the
// previous leader acknowledged. Every write is decided from a read, so each
// one must wait and then be answered as the previous leader would have: the
// acknowledged tasks for repeated creates and messages, and no refusal for the holder of a
// lease, or an operator or a producer who names a task the store does not show
// yet (#814).
func TestRaftNewLeaderServesOnlyFromItsWholeLog(t *testing.T) {
	s := startNewLeaderSuite(t)
	s.raise(t)
	old, followers := s.leader(t)
	const held, broken = `{"command":"HELD","payload":{},"taskId":"held"}`, `{"command":"BROKEN","payload":{},"taskId":"broken","maxAttempts":1}`
	s.must(t, old, http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"WARMUP","payload":{},"taskId":"warm-up"}`)
	for _, n := range followers {
		wait.Until(t, wait.DefaultTimeout, n.id+" to apply the first create", func() bool {
			return s.call(n, http.MethodGet, "/tasks/warm-up", "").status == http.StatusOK
		})
		s.apply[n.id].Close()
	}

	creates := map[string]string{
		"taskId":           `{"command":"SYNC","payload":{},"taskId":"t1"}`,
		"idempotencyKey":   `{"command":"SYNC","payload":{},"idempotencyKey":"order-1"}`,
		"deduplicationKey": `{"command":"SYNC","payload":{},"deduplicationKey":"channel-7"}`,
	}
	acked := map[string]httpAnswer{}
	for by, body := range creates {
		acked[by] = s.must(t, old, http.StatusAccepted, http.MethodPost, "/tasks", body)
	}
	const policy, publish = `{"priorityTiers":[0],"maxAttempts":1}`, `{"payload":{},"messageId":"message"}`
	s.must(t, old, http.StatusCreated, http.MethodPut, "/admin/topics/orders", policy)
	s.must(t, old, http.StatusCreated, http.MethodPut, "/admin/topics/orders/subscriptions/billing", policy)
	published := s.must(t, old, http.StatusAccepted, http.MethodPost, "/topics/orders/publish", publish)
	s.must(t, old, http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"UNWANTED","payload":{},"taskId":"unwanted"}`)
	s.must(t, old, http.StatusAccepted, http.MethodPost, "/tasks", held)
	s.must(t, old, http.StatusOK, http.MethodPost, "/tasks/claim", `{"commands":["HELD"],"leaseSeconds":300}`)
	s.must(t, old, http.StatusAccepted, http.MethodPost, "/tasks", broken)
	s.must(t, old, http.StatusOK, http.MethodPost, "/tasks/claim", `{"commands":["BROKEN"],"leaseSeconds":300}`)
	s.must(t, old, http.StatusOK, http.MethodPost, "/tasks/broken/nack", `{"reason":"broken"}`)
	if err := old.shutdown(); err != nil {
		t.Fatalf("leader shutdown: %v", err)
	}

	next, _ := s.leader(t)
	wait.Until(t, wait.DefaultTimeout, "the new leader's state machine to be held", func() bool { return s.apply[next.id].Waiting() == 1 })
	if got := s.call(next, http.MethodGet, "/tasks/t1", ""); got.status != http.StatusNotFound {
		t.Fatalf("the new leader already applied the creates (%d); the test proves nothing", got.status)
	}

	type write struct {
		name, path, body string
		status           int
	}
	writes := []write{
		{"result", "/tasks/held/result", `{"status":"COMPLETED","result":{"ok":true}}`, http.StatusOK},
		{"requeue", "/admin/tasks/broken/requeue", "", http.StatusOK},
		{"cancel", "/tasks/unwanted/cancel", "", http.StatusOK},
		{"publish", "/topics/orders/publish", publish, http.StatusAccepted},
	}
	for by, body := range creates {
		writes = append(writes, write{by, "/tasks", body, http.StatusAccepted})
	}
	answers := make([]chan httpAnswer, len(writes))
	for i, w := range writes {
		answers[i] = make(chan httpAnswer, 1)
		go func() { answers[i] <- s.call(next, http.MethodPost, w.path, w.body) }()
	}
	// None can be answered yet. The wait gives a server that reads too early
	// the time to do it; one that does not passes however long it is.
	wait.Poll(300*time.Millisecond, func() bool {
		for i, w := range writes {
			if len(answers[i]) > 0 {
				t.Errorf("%s was answered from a store that is behind", w.name)
				return true
			}
		}
		return false
	})
	for _, gate := range s.apply {
		gate.Open()
	}
	for i, w := range writes {
		got := <-answers[i]
		if got.err != nil || got.status != w.status {
			t.Errorf("%s: %d %s (err=%v), want %d", w.name, got.status, got.body, got.err, w.status)
			continue
		}
		if w.name == "publish" && got.body != published.body {
			t.Errorf("the message became %s, want the acknowledged %s", got.body, published.body)
		}
		if first, isCreate := acked[w.name]; isCreate {
			if a, b := got.task(), first.task(); a.ID != b.ID || !a.CreatedAt.Equal(b.CreatedAt) {
				t.Errorf("create by %s made task %s at %s, want the acknowledged %s of %s", w.name, a.ID, a.CreatedAt, b.ID, b.CreatedAt)
			}
		}
	}
	for queue, want := range map[string]int{"SYNC": len(creates), "orders:billing": 1} {
		var stats struct{ Ready int }
		got := s.must(t, next, http.StatusOK, http.MethodGet, "/admin/queues/"+queue, "")
		if err := json.Unmarshal([]byte(got.body), &stats); err != nil || stats.Ready != want {
			t.Errorf("%s: %s ready tasks (err=%v), want %d", queue, got.body, err, want)
		}
	}
}
