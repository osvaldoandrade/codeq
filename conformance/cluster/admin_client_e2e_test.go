package cluster

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// adminOf returns an admin client with the addresses of these nodes.
func adminOf(t *testing.T, nodes ...*suite.Member) *adminclient.Client {
	t.Helper()
	urls := make([]string, len(nodes))
	for i, n := range nodes {
		urls[i] = n.URL()
	}
	client, err := adminclient.New(adminclient.Config{HTTPBaseURL: strings.Join(urls, ","), Token: "dev-token", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// An operator replaces a node with pkg/adminclient alone. The client knows several nodes,
// of which one after the other is gone, and says itself what stands in the way.
func TestAnOperatorWithTheAdminClient(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	together := false
	c := newMemberCluster(t, shards, func(cfg *node.Settings) { cfg.Raft.KeepLeadersTogether = &together })
	one, two, three := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	client := adminOf(t, c.Nodes...)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	expect := func(what string, change *adminclient.MemberChange, err error, id string) {
		t.Helper()
		if err != nil || change.ID != id || change.Shards != shards {
			t.Fatalf("%s: %+v, %v", what, change, err)
		}
	}
	members := func(leader string, want ...*suite.Member) {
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
				wanted = append(wanted, n.ID)
			}
			if shard.Number != i || !slices.Equal(ids, wanted) || leader != "" && shard.Leader != leader {
				t.Errorf("shard %d is %+v, want the members %q and the leader %q", i, shard, wanted, leader)
			}
		}
	}

	trail := func() (did []string) {
		t.Helper()
		for record, err := range client.Audit(ctx, adminclient.AuditQuery{Limit: 3}) {
			if err != nil {
				t.Fatal(err)
			}
			if record.Outcome == "succeeded" {
				did = append(did, strings.TrimSpace(record.Action+" "+record.Target))
			}
		}
		slices.Reverse(did)
		return did
	}

	// One node has to lead every shard before there can be a backup.
	c.split()
	before := len(trail())
	first, second := c.leaderOf(0, c.Nodes...), c.leaderOf(1, c.Nodes...)
	var file bytes.Buffer
	var split *adminclient.LeadershipSplitError
	leaders := []adminclient.ShardLeader{{Shard: 0, NodeID: first.ID}, {Shard: 1, NodeID: second.ID}}
	if err := client.Backup(ctx, &file); !errors.As(err, &split) || !errors.Is(err, domain.ErrLeadershipSplit) || !slices.Equal(split.Leaders, leaders) || file.Len() != 0 {
		t.Fatalf("a backup of shards with two leaders: %v and %d bytes, want the leaders %v", err, file.Len(), leaders)
	}
	change, err := client.TransferLeadership(ctx, split.Leaders[1].NodeID)
	expect("a transfer", change, err, second.ID)
	members(second.ID, one, two, three)
	task := c.createTask()
	if err := client.Backup(ctx, &file); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "codeq.tar")
	if err := os.WriteFile(saved, file.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(t, &file); err != nil {
		t.Fatalf("the backup is not whole: %v", err)
	}
	if m := manifestOf(t, saved); m.NumShards != shards {
		t.Fatalf("the backup is %+v", m)
	}

	// The new node starts while the client waits for it already.
	four, address := c.newNode("node-4"), c.freeRaftAddr()
	added := make(chan struct{})
	go func() {
		defer close(added)
		change, err = client.AddMember(ctx, adminclient.Member{ID: four.ID, RaftAddr: address, HTTPAddr: four.URL()})
	}()
	time.Sleep(2 * time.Second)
	c.Start(four, c.joining(four, address, nil))
	<-added
	expect("a new node", change, err, four.ID)
	members("", one, two, three, four)
	change, err = client.AddMember(ctx, adminclient.Member{ID: four.ID, RaftAddr: address, HTTPAddr: four.URL()})
	if expect("the same node again", change, err, four.ID); change.Changed {
		t.Errorf("the node was added twice: %+v", change)
	}

	three.Stop()
	change, err = client.RemoveMember(ctx, three.ID)
	expect("a dead node", change, err, three.ID)
	members("", one, two, four)
	four.Stop()
	if _, err := client.RemoveMember(ctx, two.ID); !errors.Is(err, domain.ErrQuorumAtRisk) || !strings.Contains(err.Error(), "node-4 does not answer") {
		t.Errorf("a node that the quorum needs: %v", err)
	}
	change, err = client.RemoveMember(ctx, four.ID)
	expect("the new node", change, err, four.ID)
	var several *adminclient.AddressError
	if _, err := client.ForceRemoveMember(ctx, two.ID); !errors.As(err, &several) {
		t.Errorf("a forced removal went to one of several nodes: %v", err)
	}
	change, err = adminOf(t, one).ForceRemoveMember(ctx, two.ID)
	expect("the last but one", change, err, two.ID)
	members(one.ID, one)

	status, err := adminOf(t, one).RaftStatus(ctx)
	if err != nil || !status.Enabled || len(status.Shards) != shards || !status.Shards[1].IsLeader || status.Shards[1].Standing != "voter" {
		t.Errorf("the status is %+v, %v", status, err)
	}
	if found, err := client.GetTask(ctx, task); err != nil || found.ID != task {
		t.Errorf("the task from before is %+v, %v", found, err)
	}
	want := []string{
		"cluster.transfer " + second.ID, "cluster.backup", "cluster.member_add node-4", // the second one has changed nothing
		"cluster.member_remove node-3", "cluster.member_remove node-4", "cluster.member_remove node-2",
	}
	if did := trail()[before:]; !slices.Equal(did, want) {
		t.Errorf("the trail is\n%q, want\n%q", did, want)
	}
}
