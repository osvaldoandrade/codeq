package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// memberCluster is a Raft cluster whose nodes come and go while it runs. It
// starts with three.
type memberCluster struct {
	*versionCluster
	shards int
}

// newMemberCluster starts the first three nodes and waits until they take
// writes.
func newMemberCluster(t *testing.T, shards int) *memberCluster {
	t.Helper()
	c := &memberCluster{versionCluster: newVersionCluster(t), shards: shards}
	// The node that forms the cluster starts last, so its peers listen already.
	for _, n := range []*versionNode{c.nodes[1], c.nodes[2], c.nodes[0]} {
		c.start(n, current, c.sharded(n, nil))
	}
	c.waitWrites()
	return c
}

// sharded sets the number of shards of a node, and then what change does.
func (c *memberCluster) sharded(n *versionNode, change func(*config.Config)) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: n.dir, fwdNumShards: c.shards})
		if change != nil {
			change(cfg)
		}
	}
}

// newcomer starts a node that waits to be added. It knows the members only by
// raft.join, and they do not know it at all.
func (c *memberCluster) newcomer(id string, change func(*config.Config)) *versionNode {
	c.t.Helper()
	free, err := ports.Free(1)
	if err != nil {
		c.t.Fatal(err)
	}
	n := &versionNode{id: id, dir: c.t.TempDir() + "/pebble"}
	n.server = httptest.NewServer(n)
	c.t.Cleanup(func() { n.stop(); n.server.Close() })
	c.startNewcomer(n, "127.0.0.1:"+portString(free[0]), change)
	return n
}

// startNewcomer starts such a node, or starts it again.
func (c *memberCluster) startNewcomer(n *versionNode, raftAddr string, change func(*config.Config)) {
	c.t.Helper()
	c.start(n, current, c.sharded(n, func(cfg *config.Config) {
		cfg.Raft.BindAddr, cfg.Raft.Bootstrap, cfg.Raft.Join = raftAddr, false, []string{c.nodes[0].server.URL}
		cfg.Raft.Peers, cfg.Raft.PeerHTTPAddrs = map[string]string{n.id: raftAddr}, nil
		if change != nil {
			change(cfg)
		}
	}))
}

// groups returns the Raft groups of a node.
func (n *versionNode) groups() []*raftpkg.DB {
	groups := make([]*raftpkg.DB, len(n.app.RaftGroups))
	for i, g := range n.app.RaftGroups {
		groups[i], _ = g.(*raftpkg.DB)
	}
	return groups
}

// onLeaders makes one change in every group, on whichever node leads it.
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
	expectLive(t, n.server.URL)
	if code, body := healthGet(t, n.server.URL, "/version"); code != http.StatusOK || !strings.Contains(body, `"nodeId":"`+n.id+`"`) {
		t.Fatalf("%s: GET /version = %d %s", standing, code, body)
	}
	waitReadiness(t, n.server.URL, "/readyz", http.StatusServiceUnavailable, bodyNoMember)
	for method, path := range map[string]string{http.MethodGet: pathTasks + "/some-task", http.MethodPost: pathTasks} {
		code, body := doJSON(t, t.Context(), method, n.server.URL+path, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"leader_unavailable"`) || !strings.Contains(body, reason) {
			t.Fatalf("%s: %s %s = %d %s, want 503 that says %q", standing, method, path, code, body, reason)
		}
	}
	view := getStatus(t, n.server.URL)
	for _, g := range view.Groups {
		if g.Standing != string(standing) || g.IsLeader || g.HasLeader || g.LeaderHTTPAddr != "" {
			t.Fatalf("GET /raft/status = %+v, want %s and no leader", view, standing)
		}
	}
	for name, open := range map[string]func(context.Context, *grpc.ClientConn) error{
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
		conn, err := grpc.NewClient(name, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		err = open(t.Context(), conn)
		_ = conn.Close()
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: a stream ends with %v, want Unavailable and %q", standing, err, reason)
		}
	}
}

// A node answers for the cluster only while it is a member. Before it has
// nothing to answer with, and after it has what the cluster was the day it
// left; it also remembers the leader of that day.
func TestANodeServesOnlyWhileItIsAMember(t *testing.T) {
	c := newMemberCluster(t, 2)
	status, created := doJSON(t, t.Context(), http.MethodPost, c.nodes[0].server.URL+pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
	var task struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(created), &task); err != nil || status != http.StatusAccepted {
		t.Fatalf("create = %d %s", status, created)
	}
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
	if code, body := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task.ID, fwdToken, nil, nil); code != http.StatusServiceUnavailable || !strings.Contains(body, "has not caught up") {
		t.Fatalf("a node without a vote answers %d %s", code, body)
	}

	c.onLeaders("promote node-4", func(ctx context.Context, leader *raftpkg.DB) error {
		_, err := leader.AddVoter(ctx, n.id, raftAddr, 0)
		return err
	})
	waitReadiness(t, n.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
	wait.Until(t, wait.DefaultTimeout, "the task on node-4", func() bool {
		code, _ := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task.ID, fwdToken, nil, nil)
		return code == http.StatusOK
	})

	c.onLeaders("remove node-4", func(ctx context.Context, leader *raftpkg.DB) error {
		_, err := leader.RemoveServer(ctx, n.id, 0)
		return err
	})
	wait.Until(t, wait.DefaultTimeout, "node-4 to learn that it was removed", func() bool { return n.app.CheckServing() != nil })
	expectNoMember(t, n, membership.Removed, "it was removed")

	// It knows it after a restart too.
	n.stop()
	c.startNewcomer(n, raftAddr, withStreams)
	expectNoMember(t, n, membership.Removed, "it was removed")
}
