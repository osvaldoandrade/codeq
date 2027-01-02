package tasks

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestNewApplication_Pebble exercises the Pebble dispatch path end-to-end:
// the full app boots, mounts the HTTP engine, and creates+claims+results a
// task through the public REST surface. This is the smoke test that proves
// the persistence switch actually runs.
func TestNewApplication_Pebble(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pcfg, _ := json.Marshal(map[string]any{"path": dir})

	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	cfg.ResultWebhookMaxAttempts = 3
	server := suite.StartWith(t, cfg)

	// Enqueue a task.
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /tasks: %v", err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Claim
	claimReq, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/claim", strings.NewReader(`{"commands":["GENERATE_MASTER"],"leaseSeconds":60,"waitSeconds":0}`))
	claimReq.Header.Set("Authorization", "Bearer dev-token")
	claimReq.Header.Set("Content-Type", "application/json")
	claimResp, err := http.DefaultClient.Do(claimReq)
	if err != nil {
		t.Fatalf("POST /claim: %v", err)
	}
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from claim, got %d", claimResp.StatusCode)
	}
	var claimed map[string]any
	_ = json.NewDecoder(claimResp.Body).Decode(&claimed)
	claimResp.Body.Close()
	id, _ := claimed["id"].(string)
	if id == "" {
		t.Fatalf("claim returned no id: %+v", claimed)
	}

	// Submit result
	resultReq, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/"+id+"/result", strings.NewReader(`{"status":"COMPLETED","result":{"ok":true}}`))
	resultReq.Header.Set("Authorization", "Bearer dev-token")
	resultReq.Header.Set("Content-Type", "application/json")
	resultResp, err := http.DefaultClient.Do(resultReq)
	if err != nil {
		t.Fatalf("POST /result: %v", err)
	}
	if resultResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from result, got %d", resultResp.StatusCode)
	}
	resultResp.Body.Close()
}
