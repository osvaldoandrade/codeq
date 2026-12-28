package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	pathCluster  = pathAdmin + "/cluster"
	pathMembers  = pathCluster + "/members"
	pathTransfer = pathCluster + "/transfer"

	// operatorAuth lets the one token of these clusters change their members too.
	operatorAuth = `{"token":"dev-token","subject":"ops","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`
)

// memberCluster is a Raft cluster whose nodes come and go while it runs. It
// starts with three.
type memberCluster struct {
	*versionCluster
	shards int
	// every edits the configuration of each node, after the cluster has.
	every func(*config.Config)
}

// newMemberCluster starts the first three nodes and waits until their members can
// be changed.
func newMemberCluster(t *testing.T, shards int, every func(*config.Config)) *memberCluster {
	t.Helper()
	return newMemberClusterAt(t, membershipVersion, shards, every)
}

// newMemberClusterAt waits until the cluster is at another version instead.
func newMemberClusterAt(t *testing.T, version clusterversion.Version, shards int, every func(*config.Config)) *memberCluster {
	t.Helper()
	buildVersions = func() clusterversion.Range {
		return clusterversion.Range{Max: max(clusterversion.Build().Max, membershipVersion)}
	}
	t.Cleanup(func() { buildVersions = clusterversion.Build })
	c := &memberCluster{versionCluster: newVersionCluster(t), shards: shards, every: every}
	for _, n := range c.nodes {
		c.raftPeers[n.id] = c.freeRaftAddr()
	}
	// The node that forms the cluster starts last, so its peers listen already.
	for _, n := range []*versionNode{c.nodes[1], c.nodes[2], c.nodes[0]} {
		c.start(n, current, c.configured(n, nil))
	}
	c.waitWrites()
	c.waitVersion(version)
	return c
}

// freeRaftAddr returns an address with room for the ports of every shard.
func (c *memberCluster) freeRaftAddr() string {
	c.t.Helper()
	for {
		free, err := ports.Free(c.shards)
		if err != nil {
			c.t.Fatal(err)
		}
		if free[c.shards-1]-free[0] == c.shards-1 {
			return "127.0.0.1:" + portString(free[0])
		}
	}
}

// configured is the configuration of a node, and then what change does.
func (c *memberCluster) configured(n *versionNode, change func(*config.Config)) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: n.dir, fwdNumShards: c.shards})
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
func (c *memberCluster) newcomer(id string, change func(*config.Config)) *versionNode {
	c.t.Helper()
	n := c.newNode(id)
	c.start(n, current, c.joining(n, c.freeRaftAddr(), change))
	return n
}

// newNode returns a node that does not run yet.
func (c *memberCluster) newNode(id string) *versionNode {
	c.t.Helper()
	n := &versionNode{id: id, dir: c.t.TempDir() + "/pebble"}
	n.server = httptest.NewServer(n)
	c.t.Cleanup(func() { n.stop(); n.server.Close() })
	return n
}

// joining is the configuration of such a node.
func (c *memberCluster) joining(n *versionNode, raftAddr string, change func(*config.Config)) func(*config.Config) {
	return c.configured(n, func(cfg *config.Config) {
		cfg.Raft.BindAddr, cfg.Raft.Bootstrap, cfg.Raft.Join = raftAddr, false, []string{c.nodes[0].server.URL}
		cfg.Raft.Peers, cfg.Raft.PeerHTTPAddrs = map[string]string{n.id: raftAddr}, nil
		if change != nil {
			change(cfg)
		}
	})
}

// createTask creates a task once the group it belongs to has a leader.
func (c *memberCluster) createTask() (id string) {
	c.t.Helper()
	var task struct {
		ID string `json:"id"`
	}
	wait.Until(c.t, 20*time.Second, "a task", func() bool {
		status, _ := doJSON(c.t, c.t.Context(), http.MethodPost, c.nodes[0].server.URL+pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, &task)
		return status == http.StatusAccepted
	})
	return task.ID
}

// operate sends a request of an operator to a node.
func (c *memberCluster) operate(n *versionNode, method, path string, body, out any) (int, string) {
	c.t.Helper()
	return doJSON(c.t, c.t.Context(), method, n.server.URL+path, fwdToken, body, out)
}

// memberOf is what an operator says about a node to add it.
func memberOf(n *versionNode) membership.Member {
	return membership.Member{ID: n.id, RaftAddr: n.app.Config.Raft.BindAddr, HTTPAddr: n.server.URL}
}

// change asks a node for a change until it is made. On a busy machine a
// leadership can end at any moment, and then the answer is to ask again.
func (c *memberCluster) change(through *versionNode, method, path string, body any) membership.Outcome {
	c.t.Helper()
	var (
		outcome membership.Outcome
		status  int
		answer  string
	)
	if !wait.Poll(90*time.Second, func() bool {
		status, answer = c.operate(through, method, path, body, &outcome)
		return status != http.StatusServiceUnavailable
	}) || status != http.StatusOK || outcome.Groups != c.shards {
		c.t.Fatalf("%s %s through %s = %d %s", method, path, through.id, status, answer)
	}
	return outcome
}

func (c *memberCluster) add(through, n *versionNode) membership.Outcome {
	c.t.Helper()
	return c.change(through, http.MethodPost, pathMembers, memberOf(n))
}

func (c *memberCluster) remove(through *versionNode, id string) membership.Outcome {
	c.t.Helper()
	return c.change(through, http.MethodDelete, pathMembers+"/"+id, nil)
}

// members returns what a node says about the members, once every one of them
// has reported how far it is.
func (c *memberCluster) members(through *versionNode) membership.Overview {
	c.t.Helper()
	var (
		overview membership.Overview
		status   int
		answer   string
	)
	if !wait.Poll(30*time.Second, func() bool {
		overview = membership.Overview{}
		status, answer = c.operate(through, http.MethodGet, pathMembers, nil, &overview)
		silent := func(m membership.MemberOverview) bool {
			return m.AppliedIndex == nil || m.LastContactMs == nil && !m.Leader
		}
		return status == http.StatusOK && !slices.ContainsFunc(overview.Groups, func(g membership.GroupOverview) bool {
			return g.Leader == "" || slices.ContainsFunc(g.Members, silent)
		})
	}) {
		c.t.Fatalf("GET %s through %s = %d %s", pathMembers, through.id, status, answer)
	}
	return overview
}

// expectMembers fails unless the voters of every group are exactly these nodes,
// each known by its addresses, and nothing else is left of anybody.
func (c *memberCluster) expectMembers(through *versionNode, want ...*versionNode) {
	c.t.Helper()
	overview := c.members(through)
	if len(overview.Groups) != c.shards || len(overview.Leftover) != 0 {
		c.t.Fatalf("the members are %+v", overview)
	}
	slices.SortFunc(want, func(a, b *versionNode) int { return strings.Compare(a.id, b.id) })
	for i, g := range overview.Groups {
		for j, m := range g.Members {
			if len(g.Members) != len(want) || m.ID != want[j].id || m.Suffrage != membership.Voter || m.Leader != (m.ID == g.Leader) ||
				m.HTTPAddr != want[j].server.URL || m.RaftAddr != want[j].groups()[i].AdvertiseAddr() {
				c.t.Fatalf("group %d has the members %+v", i, g.Members)
			}
		}
	}
}

// groups returns the Raft groups of a node.
func (n *versionNode) groups() []*raftpkg.DB {
	groups := make([]*raftpkg.DB, len(n.app.RaftGroups))
	for i, g := range n.app.RaftGroups {
		groups[i], _ = g.(*raftpkg.DB)
	}
	return groups
}

// onLeaders makes one change in every group, on whichever node leads it, as the
// administrative routes never would.
func (c *memberCluster) onLeaders(what string, change func(ctx context.Context, leader *raftpkg.DB) error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for shard := range c.shards {
		var last error
		if !wait.Poll(20*time.Second, func() bool {
			for _, n := range c.nodes {
				if g := n.groups()[shard]; g.IsLeader() {
					last = change(ctx, g)
					return last == nil
				}
			}
			return false
		}) {
			c.t.Fatalf("%s in group %d: %v", what, shard, last)
		}
	}
}

// expectNoMember checks everything a node answers while it is no member.
func expectNoMember(t *testing.T, n *versionNode, standing membership.Standing, reason string) {
	t.Helper()
	waitReadiness(t, n.server.URL, "/readyz", http.StatusServiceUnavailable, bodyNoMember)
	view := getStatus(t, n.server.URL)
	for _, g := range view.Groups {
		if g.Standing != string(standing) || g.IsLeader || g.HasLeader || g.LeaderHTTPAddr != "" {
			t.Fatalf("GET /raft/status = %+v, want %s and no leader", view, standing)
		}
	}
	expectRefusals(t, n, reason)
}

// expectRefusals checks that a node that must not serve still says who it is, and
// refuses requests and streams with the reason.
func expectRefusals(t *testing.T, n *versionNode, reason string) {
	t.Helper()
	expectLive(t, n.server.URL)
	if code, body := healthGet(t, n.server.URL, "/version"); code != http.StatusOK || !strings.Contains(body, `"nodeId":"`+n.id+`"`) {
		t.Fatalf("GET /version = %d %s", code, body)
	}
	for method, path := range map[string]string{http.MethodGet: pathTasks + "/some-task", http.MethodPost: pathTasks} {
		code, body := doJSON(t, t.Context(), method, n.server.URL+path, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"leader_unavailable"`) || !strings.Contains(body, reason) {
			t.Fatalf("%s %s = %d %s, want 503 that says %q", method, path, code, body, reason)
		}
	}
	for addr, open := range map[string]func(context.Context, *grpc.ClientConn) error{
		n.app.Config.WorkerStreamAddr: func(ctx context.Context, conn *grpc.ClientConn) error {
			stream, err := workerpb.NewWorkerStreamClient(conn).Stream(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
			return err
		},
		n.app.Config.ProducerStreamAddr: func(ctx context.Context, conn *grpc.ClientConn) error {
			stream, err := producerpb.NewProducerStreamClient(conn).Stream(ctx)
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
	}
}

// A node answers for the cluster only while it is a member. Before it has
// nothing to answer with, and after it has what the cluster was the day it
// left; it also remembers the leader of that day.
func TestANodeServesOnlyWhileItIsAMember(t *testing.T) {
	c := newMemberCluster(t, 2, nil)
	task := c.createTask()
	streams, err := ports.Free(2)
	if err != nil {
		t.Fatal(err)
	}
	withStreams := func(cfg *config.Config) {
		cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = "127.0.0.1:"+portString(streams[0]), "127.0.0.1:"+portString(streams[1])
	}
	n := c.newcomer("node-4", withStreams)
	raftAddr := n.app.Config.Raft.BindAddr
	expectNoMember(t, n, membership.NotAdded, "waits to be added")

	c.onLeaders("add node-4", func(ctx context.Context, leader *raftpkg.DB) error {
		_, err := leader.AddNonvoter(ctx, n.id, raftAddr, 0)
		return err
	})
	// It gets the log and has no vote: it may be far behind.
	wait.Until(t, wait.DefaultTimeout, "node-4 to learn that it is being added", func() bool {
		return n.app.CheckServing().Error() == (&membership.NotServingError{Standing: membership.NonVoter}).Error()
	})
	if code, body := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task, fwdToken, nil, nil); code != http.StatusServiceUnavailable || !strings.Contains(body, "has not caught up") {
		t.Fatalf("a node without a vote answers %d %s", code, body)
	}

	// It has a vote, and nobody has told it that it holds what goes with it. A
	// node that lost its disk finds itself there when it is started to join.
	c.onLeaders("promote node-4", func(ctx context.Context, leader *raftpkg.DB) error {
		_, err := leader.AddVoter(ctx, n.id, raftAddr, 0)
		return err
	})
	expectAnswer := func(standing membership.Standing) {
		t.Helper()
		wait.Until(t, wait.DefaultTimeout, "node-4 to be "+string(standing), func() bool {
			var not *membership.NotServingError
			return errors.As(n.app.CheckServing(), &not) && not.Standing == standing
		})
	}
	expectAnswer(membership.LostState)
	waitReadiness(t, n.server.URL, "/readyz", http.StatusServiceUnavailable, bodyNotServing)
	expectRefusals(t, n, "it started with an empty data directory")
	if code, body := c.operate(c.nodes[0], http.MethodPost, pathMembers, memberOf(n), nil); code != http.StatusConflict || !strings.Contains(body, "remove node-4 first") {
		t.Fatalf("a voter without its data is added: %d %s", code, body)
	}
	c.remove(c.nodes[0], n.id)
	expectAnswer(membership.Removed)

	c.add(c.nodes[0], n)
	serves := func() {
		t.Helper()
		waitReadiness(t, n.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
		wait.Until(t, wait.DefaultTimeout, "the task on node-4", func() bool {
			code, _ := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task, fwdToken, nil, nil)
			return code == http.StatusOK
		})
	}
	serves()

	c.remove(c.nodes[0], n.id)
	expectAnswer(membership.Removed)
	expectNoMember(t, n, membership.Removed, "it was removed")
	// It knows it after a restart too.
	c.restart(n, current, c.joining(n, raftAddr, withStreams))
	expectNoMember(t, n, membership.Removed, "it was removed")

	// With an empty directory it waits again. The log it gets then says that it
	// once had a vote, and it does not take that for one of today.
	n.stop()
	n.dir = t.TempDir() + "/pebble"
	c.start(n, current, c.joining(n, raftAddr, withStreams))
	expectNoMember(t, n, membership.NotAdded, "waits to be added")
	c.add(c.nodes[0], n)
	serves()
	c.expectMembers(n, c.nodes[0], c.nodes[1], c.nodes[2], n)
}
