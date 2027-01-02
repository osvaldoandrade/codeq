package leader

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestNewApplication_RaftEnabled boots codeq with raft.enabled=true,
// goes through the full create → claim → result REST cycle, and
// asserts the data lands on disk. Verifies the wireup in
// application_pebble.go correctly attaches the raft replicator to the
// pebble repository layer so writes flow through raft.Apply.
//
// Single-node bootstrap; multi-node failover lives in T9.
func TestNewApplication_RaftEnabled(t *testing.T) {
	node.Parallel(t)
	dir := t.TempDir()
	pcfg := suite.Storage(dir+"/pebble", 1, false)

	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	cfg.ResultWebhookMaxAttempts = 3
	cfg.Raft = node.RaftSettings{
		Enabled:             true,
		SelfID:              "node-1",
		BindAddr:            "127.0.0.1:0",
		Bootstrap:           true,
		HeartbeatMS:         50,
		ElectionMS:          50,
		LeaderLeaseMS:       50,
		CommitMS:            10,
		ApplyTimeoutSeconds: 2,
	}
	server := suite.StartWith(t, cfg)

	// Give raft a moment to elect (single-node bootstrap usually elects
	// within ~50ms with our tightened timeouts). Poll the API until
	// writes succeed.
	deadline := time.Now().Add(3 * time.Second)
	var lastErr string
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks",
			strings.NewReader(`{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`))
		req.Header.Set("Authorization", "Bearer dev-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err.Error()
			time.Sleep(50 * time.Millisecond)
			continue
		}
		body := make([]byte, 256)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted {
			break
		}
		lastErr = string(body[:n])
		time.Sleep(50 * time.Millisecond)
	}
	if time.Now().After(deadline) {
		t.Fatalf("never elected leader / accepted writes: %s", lastErr)
	}

	// Now run the standard create → claim → result cycle. Each call
	// hits a write path that's routed through raft → FSM → local
	// pebble.
	claimReq, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/claim",
		strings.NewReader(`{"commands":["GENERATE_MASTER"],"leaseSeconds":60,"waitSeconds":0}`))
	claimReq.Header.Set("Authorization", "Bearer dev-token")
	claimReq.Header.Set("Content-Type", "application/json")
	claimResp, err := http.DefaultClient.Do(claimReq)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	defer claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("claim expected 200, got %d", claimResp.StatusCode)
	}
	var claimed map[string]any
	_ = json.NewDecoder(claimResp.Body).Decode(&claimed)
	id, _ := claimed["id"].(string)
	if id == "" {
		t.Fatalf("claim returned no id: %+v", claimed)
	}

	resultReq, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/"+id+"/result",
		strings.NewReader(`{"status":"COMPLETED","result":{"ok":true}}`))
	resultReq.Header.Set("Authorization", "Bearer dev-token")
	resultReq.Header.Set("Content-Type", "application/json")
	resultResp, err := http.DefaultClient.Do(resultReq)
	if err != nil {
		t.Fatalf("result: %v", err)
	}
	defer resultResp.Body.Close()
	if resultResp.StatusCode != http.StatusOK {
		t.Fatalf("result expected 200, got %d", resultResp.StatusCode)
	}

	// Sanity: fetch the result back. Read path is local, no raft hop.
	getReq, _ := http.NewRequest(http.MethodGet, server.URL()+"/v1/codeq/tasks/"+id+"/result", nil)
	getReq.Header.Set("Authorization", "Bearer dev-token")
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("get result: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get result expected 200, got %d", getResp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(getResp.Body).Decode(&out)
	rec, _ := out["result"].(map[string]any)
	if rec == nil || rec["status"] != "COMPLETED" {
		t.Errorf("unexpected result payload: %+v", out)
	}
}
