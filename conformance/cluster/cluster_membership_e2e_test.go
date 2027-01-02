package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// operatorAuth lets the one token of these clusters change their members too.
const operatorAuth = `{"token":"dev-token","subject":"ops","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`

// memberCluster is a Raft cluster whose nodes come and go while it runs. It
// starts with three.
type memberCluster struct {
	*suite.Cluster
	shards int
	// every edits the configuration of each node, after the cluster has.
	every func(*node.Settings)
}

// newMemberCluster starts the first three nodes and waits until their members can
// be changed.
func newMemberCluster(t *testing.T, shards int, every func(*node.Settings)) *memberCluster {
	t.Helper()
	c := &memberCluster{Cluster: suite.NewCluster(t), shards: shards, every: every}
	for _, n := range c.Nodes {
		c.RaftPeers[n.ID] = c.freeRaftAddr()
	}
	// The node that forms the cluster starts last, so its peers listen already.
	for _, n := range []*suite.Member{c.Nodes[1], c.Nodes[2], c.Nodes[0]} {
		c.Start(n, c.configured(n, nil))
	}
	c.WaitWrites()
	c.WaitFormed()
	return c
}

// freeRaftAddr returns an address with room for the ports of every shard.
func (c *memberCluster) freeRaftAddr() string {
	c.T.Helper()
	for {
		free, err := ports.Free(c.shards)
		if err != nil {
			c.T.Fatal(err)
		}
		if free[c.shards-1]-free[0] == c.shards-1 {
			return "127.0.0.1:" + strconv.Itoa(free[0])
		}
	}
}

// configured is the configuration of a node, and then what change does.
func (c *memberCluster) configured(n *suite.Member, change func(*node.Settings)) func(*node.Settings) {
	return func(cfg *node.Settings) {
		cfg.PersistenceConfig, _ = json.Marshal(map[string]any{"path": n.Dir, "numShards": c.shards})
		cfg.ProducerAuthConfig = json.RawMessage(operatorAuth)
		if c.every != nil {
			c.every(cfg)
		}
		if change != nil {
			change(cfg)
		}
	}
}

// newcomer starts a node that waits to be added. It knows the members only by
// raft.join, and they do not know it at all.
func (c *memberCluster) newcomer(id string, change func(*node.Settings)) *suite.Member {
	c.T.Helper()
	n := c.newNode(id)
	c.Start(n, c.joining(n, c.freeRaftAddr(), change))
	return n
}

// newNode returns a node that does not run yet.
func (c *memberCluster) newNode(id string) *suite.Member {
	c.T.Helper()
	return c.NewMember(id)
}

// joining is the configuration of such a node.
func (c *memberCluster) joining(n *suite.Member, raftAddr string, change func(*node.Settings)) func(*node.Settings) {
	return c.configured(n, func(cfg *node.Settings) {
		cfg.Raft.BindAddr, cfg.Raft.Bootstrap, cfg.Raft.Join = raftAddr, false, []string{c.Nodes[0].URL()}
		cfg.Raft.Peers, cfg.Raft.PeerHTTPAddrs = map[string]string{n.ID: raftAddr}, nil
		if change != nil {
			change(cfg)
		}
	})
}

// createTask creates a task once the group it belongs to has a leader.
func (c *memberCluster) createTask() (id string) {
	c.T.Helper()
	var task struct {
		ID string `json:"id"`
	}
	wait.Until(c.T, 20*time.Second, "a task", func() bool {
		status, _ := suite.DoJSON(c.T, c.T.Context(), http.MethodPost, c.Nodes[0].URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, &task)
		return status == http.StatusAccepted
	})
	return task.ID
}

// operate sends a request of an operator to a node.
func (c *memberCluster) operate(n *suite.Member, method, path string, body, out any) (int, string) {
	c.T.Helper()
	return suite.DoJSON(c.T, c.T.Context(), method, n.URL()+path, "dev-token", body, out)
}

// memberOf is what an operator says about a node to add it.
func memberOf(n *suite.Member) adminclient.Member {
	return adminclient.Member{ID: n.ID, RaftAddr: n.Settings.Raft.BindAddr, HTTPAddr: n.URL()}
}

// change asks a node for a change until it is made. On a busy machine a
// leadership can end at any moment, and a voter can be too slow for the change.
// Then the answer is to ask again. A voter that is too slow to be handed the
// leadership is refused with a code that other refusals have as well.
func (c *memberCluster) change(through *suite.Member, method, path string, body any) adminclient.MemberChange {
	c.T.Helper()
	var (
		outcome adminclient.MemberChange
		status  int
		answer  string
	)
	if !wait.Poll(90*time.Second, func() bool {
		status, answer = c.operate(through, method, path, body, &outcome)
		return status != http.StatusServiceUnavailable && !tooSlow(status, answer) && !strings.Contains(answer, " cannot lead group ")
	}) || status != http.StatusOK || outcome.Shards != c.shards {
		c.T.Fatalf("%s %s through %s = %d %s", method, path, through.ID, status, answer)
	}
	return outcome
}

// tooSlow reports whether a change was refused because voters that it needs have not
// confirmed the newest entry of a group in time. The leader gives them one second, or its
// heartbeat timeout if that is longer, and on a busy machine one that is well can take
// more. The answer is the same when a voter is down, and only time tells the two apart.
func tooSlow(status int, answer string) bool {
	return status == http.StatusConflict && strings.Contains(answer, `"error":"quorum_at_risk"`)
}

func (c *memberCluster) add(through, n *suite.Member) adminclient.MemberChange {
	c.T.Helper()
	return c.change(through, http.MethodPost, "/v1/codeq/admin/cluster/members", memberOf(n))
}

func (c *memberCluster) remove(through *suite.Member, id string) adminclient.MemberChange {
	c.T.Helper()
	return c.change(through, http.MethodDelete, "/v1/codeq/admin/cluster/members/"+id, nil)
}

// members returns what a node says about the members, once every one of them
// has reported how far it is.
func (c *memberCluster) members(through *suite.Member) adminclient.Cluster {
	c.T.Helper()
	var (
		overview adminclient.Cluster
		status   int
		answer   string
	)
	if !wait.Poll(30*time.Second, func() bool {
		overview = adminclient.Cluster{}
		status, answer = c.operate(through, http.MethodGet, "/v1/codeq/admin/cluster/members", nil, &overview)
		silent := func(m adminclient.ShardMember) bool {
			return m.AppliedIndex == nil || m.LastContactMs == nil && !m.Leader
		}
		return status == http.StatusOK && !slices.ContainsFunc(overview.Shards, func(g adminclient.Shard) bool {
			return g.Leader == "" || slices.ContainsFunc(g.Members, silent)
		})
	}) {
		c.T.Fatalf("GET %s through %s = %d %s", "/v1/codeq/admin/cluster/members", through.ID, status, answer)
	}
	return overview
}

// expectMembers fails unless the voters of every group are exactly these nodes,
// each known by its addresses, and nothing else is left of anybody.
func (c *memberCluster) expectMembers(through *suite.Member, want ...*suite.Member) {
	c.T.Helper()
	overview := c.members(through)
	if len(overview.Shards) != c.shards || len(overview.Leftover) != 0 {
		c.T.Fatalf("the members are %+v", overview)
	}
	slices.SortFunc(want, func(a, b *suite.Member) int { return strings.Compare(a.ID, b.ID) })
	for i, g := range overview.Shards {
		for j, m := range g.Members {
			if len(g.Members) != len(want) || m.ID != want[j].ID || m.Suffrage != "voter" || m.Leader != (m.ID == g.Leader) ||
				m.HTTPAddr != want[j].URL() || m.RaftAddr != want[j].Status().Groups[i].SelfAddr {
				c.T.Fatalf("group %d has the members %+v", i, g.Members)
			}
		}
	}
}

// expectNoMember checks everything a node answers while it is no member.
func expectNoMember(t *testing.T, n *suite.Member, standing, why, reason string) {
	t.Helper()
	waitNoMember(t, n.URL(), why, false)
	// The node stops serving when the first of its groups knows. Each group
	// learns it from its own log, so the others follow a moment later.
	var last string
	settled := wait.Poll(wait.DefaultTimeout, func() bool {
		view := suite.GetStatus(t, n.URL())
		last = fmt.Sprintf("%+v", view)
		for _, g := range view.Groups {
			if g.Standing != standing || g.IsLeader || g.HasLeader || g.LeaderHTTPAddr != "" {
				return false
			}
		}
		return true
	})
	if !settled {
		t.Fatalf("GET /raft/status = %s, want %s and no leader", last, standing)
	}
	expectRefusals(t, n, reason)
}

// expectRefusals checks that a node that must not serve still says who it is, and
// refuses requests and streams with the reason.
func expectRefusals(t *testing.T, n *suite.Member, reason string) {
	t.Helper()
	suite.ExpectLive(t, n.URL())
	if code, body := suite.HealthGet(t, n.URL(), "/version"); code != http.StatusOK || !strings.Contains(body, `"nodeId":"`+n.ID+`"`) {
		t.Fatalf("GET /version = %d %s", code, body)
	}
	if code, body := suite.DoJSON(t, t.Context(), http.MethodGet, n.URL()+"/v1/codeq/whoami", "dev-token", nil, nil); code != http.StatusOK {
		t.Fatalf("GET /whoami = %d %s", code, body)
	}
	for method, path := range map[string]string{http.MethodGet: "/v1/codeq/tasks/some-task", http.MethodPost: "/v1/codeq/tasks"} {
		code, body := suite.DoJSON(t, t.Context(), method, n.URL()+path, "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"leader_unavailable"`) || !strings.Contains(body, reason) {
			t.Fatalf("%s %s = %d %s, want 503 that says %q", method, path, code, body, reason)
		}
	}
	for addr, open := range map[string]func(context.Context, *grpc.ClientConn) error{
		n.Settings.WorkerStreamAddr: func(ctx context.Context, conn *grpc.ClientConn) error {
			stream, err := workerv1.NewWorkerStreamClient(conn).Stream(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
			return err
		},
		n.Settings.ProducerStreamAddr: func(ctx context.Context, conn *grpc.ClientConn) error {
			stream, err := producerv1.NewProducerStreamClient(conn).Stream(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
			return err
		},
	} {
		if addr == "" {
			continue // the node runs without streams
		}
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		err = open(t.Context(), conn)
		_ = conn.Close()
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), reason) {
			t.Fatalf("a stream ends with %v, want Unavailable and %q", err, reason)
		}
		expectNotServing(t, addr)
	}
}

// expectNotServing checks that the port of a stream tells a probe and a load balancer
// that the node must not serve, and a tool which services it has.
func expectNotServing(t *testing.T, addr string) {
	t.Helper()
	port := suite.WorkerPort(t.Context(), t, addr, insecure.NewCredentials())
	port.Becomes("", suite.NotServing)
	port.Told(port.Watch(""), suite.NotServing)
	if len(port.Services()) == 0 {
		t.Fatalf("%s names no services", addr)
	}
}

// welcomeAFarBehind tells a node, when the leader welcomes it, that the cluster has more
// entries than there are. The leader gets no answer before goOn is closed.
func welcomeAFarBehind(t *testing.T, welcomed chan<- struct{}, goOn <-chan struct{}) node.Middleware {
	t.Helper()
	var once sync.Once
	return func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path != "/v1/codeq/admin/cluster/node/welcome" {
			next.ServeHTTP(w, r)
			return
		}
		var welcome map[string]any
		if err := json.NewDecoder(r.Body).Decode(&welcome); err != nil {
			t.Errorf("the welcome: %v", err)
		}
		entries, _ := welcome["entries"].([]any)
		for i := range entries {
			entries[i] = uint64(1 << 40)
		}
		body, _ := json.Marshal(welcome)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		next.ServeHTTP(w, r)
		once.Do(func() { close(welcomed) })
		<-goOn
	}
}

// A node answers for the cluster only while it is a member. Before it has
// nothing to answer with, and after it has what the cluster was the day it
// left; it also remembers the leader of that day.
func TestANodeServesOnlyWhileItIsAMember(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 2, nil)
	task := c.createTask()
	streams, err := ports.Free(2)
	if err != nil {
		t.Fatal(err)
	}
	withStreams := func(cfg *node.Settings) {
		cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = "127.0.0.1:"+strconv.Itoa(streams[0]), "127.0.0.1:"+strconv.Itoa(streams[1])
	}
	n := c.newcomer("node-4", withStreams)
	raftAddr := n.Settings.Raft.BindAddr
	expectNoMember(t, n, "not-added", notAdded, "waits to be added")

	// It is a member, and takes no part before somebody tells it so. Then it gets
	// the log. It has no vote: it may be far behind.
	welcomed, goOn := make(chan struct{}), make(chan struct{})
	n.Meddle(welcomeAFarBehind(t, welcomed, goOn))
	added := make(chan struct{})
	go func() {
		defer close(added)
		c.add(c.Nodes[0], n)
	}()
	<-welcomed
	waitNoMember(t, n.URL(), noVote, true)
	expectRefusals(t, n, "has not caught up")
	n.Meddle(nil)
	close(goOn)
	<-added
	serves := func() {
		t.Helper()
		suite.WaitReadiness(t, n.URL(), "/readyz", http.StatusOK, allWell)
		wait.Until(t, wait.DefaultTimeout, "the task on node-4", func() bool {
			code, _ := suite.DoJSON(t, t.Context(), http.MethodGet, n.URL()+"/v1/codeq/tasks/"+task, "dev-token", nil, nil)
			return code == http.StatusOK
		})
	}
	serves()

	c.remove(c.Nodes[0], n.ID)
	expectNoMember(t, n, "removed", wasRemoved, "it was removed")
	// It knows it after a restart too.
	c.Restart(n, c.joining(n, raftAddr, withStreams))
	expectNoMember(t, n, "removed", wasRemoved, "it was removed")

	// With an empty directory it waits again.
	n.Stop()
	n.Dir = filepath.Join(t.TempDir(), "store")
	c.Start(n, c.joining(n, raftAddr, withStreams))
	expectNoMember(t, n, "not-added", notAdded, "waits to be added")
	c.add(c.Nodes[0], n)
	serves()
	c.expectMembers(n, c.Nodes[0], c.Nodes[1], c.Nodes[2], n)
}

// A load balancer leads new connections to another node once one was removed, and a
// client that keeps its connection stays. So the node ends it with the first refusal.
func TestARemovedNodeSendsItsClientsAway(t *testing.T) {
	node.Parallel(t)
	c := newMemberCluster(t, 1, nil)
	removed := c.Nodes[2]
	client := &http.Client{Transport: &http.Transport{}, Timeout: node.RequestTimeout}
	defer client.CloseIdleConnections()
	// ask says too whether the request went over a connection that was open already.
	ask := func() (answer string, kept bool) {
		t.Helper()
		trace := &httptrace.ClientTrace{GotConn: func(conn httptrace.GotConnInfo) { kept = conn.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, "http://"+removed.Address+"/v1/codeq/admin/cluster/members", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer dev-token")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body), kept
	}
	ask()
	if answer, kept := ask(); !kept {
		t.Fatalf("a member ends the connection with its answer %s", answer)
	}

	c.remove(c.Nodes[0], removed.ID)
	kept := false
	var before []string
	wait.Until(t, wait.DefaultTimeout, "the removed node to refuse requests", func() bool {
		var answer string
		answer, kept = ask()
		before = append(before, fmt.Sprintf("kept=%v %.160s", kept, answer))
		return strings.Contains(answer, "it was removed")
	})
	if !kept {
		t.Errorf("the first refusal came over a new connection, want the one that was open; the answers: %q", before)
	}
	if answer, kept := ask(); kept {
		t.Errorf("the client asks again over the same connection and gets %s", answer)
	}
}
