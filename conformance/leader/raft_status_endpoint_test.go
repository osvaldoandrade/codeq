package leader

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

func TestRaftStatusEndpoint_RaftDisabled(t *testing.T) {
	t.Parallel()
	pcfg, _ := json.Marshal(map[string]any{"path": t.TempDir() + "/pebble"})
	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	srv := suite.StartWith(t, cfg)

	resp := suite.GetStatus(t, srv.URL())
	if resp.Enabled {
		t.Errorf("raft disabled: want Enabled=false, got true")
	}
	if resp.NumGroups != 0 {
		t.Errorf("raft disabled: want NumGroups=0, got %d", resp.NumGroups)
	}
}

func TestRaftStatusEndpoint_SingleShard_Leader(t *testing.T) {
	t.Parallel()
	d := openSingleNodeRaftApp(t)

	// Wait for the lone node to elect.
	deadline := time.Now().Add(3 * time.Second)
	var resp suite.RaftStatusResp
	for time.Now().Before(deadline) {
		resp = suite.GetStatus(t, d.URL())
		if len(resp.Groups) == 1 && resp.Groups[0].IsLeader {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !resp.Enabled {
		t.Fatalf("want Enabled=true, got false: %+v", resp)
	}
	if resp.NumGroups != 1 {
		t.Errorf("want NumGroups=1, got %d", resp.NumGroups)
	}
	if len(resp.Groups) != 1 {
		t.Fatalf("want 1 group, got %d", len(resp.Groups))
	}
	g := resp.Groups[0]
	if !g.IsLeader {
		t.Errorf("single-node should be leader, got isLeader=false")
	}
	if g.SelfID != "node-1" {
		t.Errorf("SelfID: want node-1, got %q", g.SelfID)
	}
	if !g.HasLeader || g.LeaderID != "node-1" {
		t.Errorf("LeaderID: want node-1 + HasLeader=true, got %q + %v", g.LeaderID, g.HasLeader)
	}
	if g.LeaderHTTPAddr != "http://127.0.0.1:8080" {
		t.Errorf("LeaderHTTPAddr: want http://127.0.0.1:8080, got %q", g.LeaderHTTPAddr)
	}
}

func openSingleNodeRaftApp(t *testing.T) *node.Node {
	t.Helper()
	pcfg := suite.Storage(t.TempDir()+"/pebble", 1, false)
	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	cfg.Raft = node.RaftSettings{
		Enabled:             true,
		SelfID:              "node-1",
		BindAddr:            node.Addresses(t, 1)[0],
		Bootstrap:           true,
		PeerHTTPAddrs:       map[string]string{"node-1": "http://127.0.0.1:8080"},
		HeartbeatMS:         50,
		ElectionMS:          50,
		LeaderLeaseMS:       50,
		CommitMS:            10,
		ApplyTimeoutSeconds: 2,
	}
	return suite.StartWith(t, cfg)
}
