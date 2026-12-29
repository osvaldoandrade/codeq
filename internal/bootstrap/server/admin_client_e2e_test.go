package server

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// adminOf returns an admin client with the addresses of these nodes.
func adminOf(t *testing.T, nodes ...*versionNode) *adminclient.Client {
	t.Helper()
	urls := make([]string, len(nodes))
	for i, n := range nodes {
		urls[i] = n.server.URL
	}
	client, err := adminclient.New(adminclient.Config{HTTPBaseURL: strings.Join(urls, ","), Token: fwdToken, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// An operator replaces a node with pkg/adminclient alone. The client knows several nodes,
// of which one after the other is gone, and says itself what stands in the way.
func TestAnOperatorWithTheAdminClient(t *testing.T) {
	const shards = 2
	together := false
	c := newMemberCluster(t, shards, func(cfg *config.Config) { cfg.Raft.KeepLeadersTogether = &together })
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	client := adminOf(t, c.nodes...)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	expect := func(what string, change *adminclient.MemberChange, err error, id string) {
		t.Helper()
		if err != nil || change.ID != id || change.Shards != shards {
			t.Fatalf("%s: %+v, %v", what, change, err)
		}
	}
	members := func(leader string, want ...*versionNode) {
		t.Helper()
		cluster, err := client.GetCluster(ctx)
		if err != nil || len(cluster.Shards) != shards || len(cluster.Leftover) != 0 || cluster.Recovery != nil {
			t.Fatalf("the cluster is %+v, %v", cluster, err)
		}
		for i, shard := range cluster.Shards {
			var ids, wanted []string
			for _, m := range shard.Members {
				ids = append(ids, m.ID)
				if m.Suffrage != "voter" || m.Leader != (m.ID == shard.Leader) {
					t.Errorf("shard %d has the member %+v", i, m)
				}
			}
			for _, n := range want {
				wanted = append(wanted, n.id)
			}
			if shard.Number != i || !slices.Equal(ids, wanted) || leader != "" && shard.Leader != leader {
				t.Errorf("shard %d is %+v, want the members %q and the leader %q", i, shard, wanted, leader)
			}
		}
	}

	// One node has to lead every shard before there can be a backup.
	c.giveLead(0, one, c.nodes...)
	c.giveLead(1, two, c.nodes...)
	var file bytes.Buffer
	var split *adminclient.LeadershipSplitError
	leaders := []adminclient.ShardLeader{{Shard: 0, NodeID: one.id}, {Shard: 1, NodeID: two.id}}
	if err := client.Backup(ctx, &file); !errors.As(err, &split) || !errors.Is(err, domain.ErrLeadershipSplit) || !slices.Equal(split.Leaders, leaders) || file.Len() != 0 {
		t.Fatalf("a backup of shards with two leaders: %v and %d bytes, want the leaders %v", err, file.Len(), leaders)
	}
	change, err := client.TransferLeadership(ctx, split.Leaders[1].NodeID)
	expect("a transfer", change, err, two.id)
	members(two.id, one, two, three)
	task := c.createTask()
	if err := client.Backup(ctx, &file); err != nil {
		t.Fatal(err)
	}
	if m, err := archive.Verify(ctx, &file); err != nil || m.NumShards != shards {
		t.Fatalf("the backup is %+v, %v", m, err)
	}

	// The new node starts while the client waits for it already.
	four, address := c.newNode("node-4"), c.freeRaftAddr()
	added := make(chan struct{})
	go func() {
		defer close(added)
		change, err = client.AddMember(ctx, adminclient.Member{ID: four.id, RaftAddr: address, HTTPAddr: four.server.URL})
	}()
	time.Sleep(2 * time.Second)
	c.start(four, current, c.joining(four, address, nil))
	<-added
	expect("a new node", change, err, four.id)
	members("", one, two, three, four)
	change, err = client.AddMember(ctx, adminclient.Member{ID: four.id, RaftAddr: address, HTTPAddr: four.server.URL})
	if expect("the same node again", change, err, four.id); change.Changed {
		t.Errorf("the node was added twice: %+v", change)
	}

	three.stop()
	change, err = client.RemoveMember(ctx, three.id)
	expect("a dead node", change, err, three.id)
	members("", one, two, four)
	four.stop()
	if _, err := client.RemoveMember(ctx, two.id); !errors.Is(err, domain.ErrQuorumAtRisk) || !strings.Contains(err.Error(), "node-4 does not answer") {
		t.Errorf("a node that the quorum needs: %v", err)
	}
	change, err = client.RemoveMember(ctx, four.id)
	expect("the new node", change, err, four.id)
	var several *adminclient.AddressError
	if _, err := client.ForceRemoveMember(ctx, two.id); !errors.As(err, &several) {
		t.Errorf("a forced removal went to one of several nodes: %v", err)
	}
	change, err = adminOf(t, one).ForceRemoveMember(ctx, two.id)
	expect("the last but one", change, err, two.id)
	members(one.id, one)

	status, err := adminOf(t, one).RaftStatus(ctx)
	if err != nil || !status.Enabled || len(status.Shards) != shards || !status.Shards[1].IsLeader || status.Shards[1].Standing != "voter" {
		t.Errorf("the status is %+v, %v", status, err)
	}
	if found, err := client.GetTask(ctx, task); err != nil || found.ID != task {
		t.Errorf("the task from before is %+v, %v", found, err)
	}
	var did []string
	for record, err := range client.Audit(ctx, adminclient.AuditQuery{Limit: 3}) {
		if err != nil {
			t.Fatal(err)
		}
		if record.Outcome == "succeeded" {
			did = append(did, record.Action+" "+record.Target)
		}
	}
	slices.Reverse(did)
	want := []string{
		"cluster.transfer node-2", "cluster.backup", "cluster.member_add node-4", // the second one has changed nothing
		"cluster.member_remove node-3", "cluster.member_remove node-4", "cluster.member_remove node-2",
	}
	for i := range did {
		did[i] = strings.TrimSpace(did[i])
	}
	if !slices.Equal(did, want) {
		t.Errorf("the trail is\n%q, want\n%q", did, want)
	}
}
