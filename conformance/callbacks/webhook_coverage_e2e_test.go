package callbacks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestWebhookCoverage_E2E exercises the three webhook paths added by
// PR #576 end-to-end against a live Pebble-backed codeq:
//   - BatchSubmit fan-out
//   - Nack → DLQ when attempts exhaust
//   - Reaper lease-expired → DLQ
//
// Each path drives the REST surface and asserts the per-task webhook
// callback actually fires with the expected payload. A captureSink
// records POSTs keyed by the task so the asserts don't race on delivery
// order.
func TestWebhookCoverage_E2E(t *testing.T) {
	t.Parallel()
	sink := suite.NewCaptureSink()
	hookSrv := httptest.NewServer(sink)
	defer hookSrv.Close()

	dir := t.TempDir()
	pcfg, _ := json.Marshal(map[string]any{"path": dir})

	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	cfg.MaxAttemptsDefault = 1 // first Nack lands the task in DLQ
	cfg.ResultWebhookMaxAttempts = 1
	cfg.Webhooks = suite.LocalReceivers()
	server := suite.StartWith(t, cfg)

	t.Run("BatchSubmit fans webhook for every successful result", func(t *testing.T) {
		t1 := createTaskWithHook(t, server.URL(), hookSrv.URL+"/batch/a")
		t2 := createTaskWithHook(t, server.URL(), hookSrv.URL+"/batch/b")
		suite.ClaimTaskByID(t, server.URL(), t1)
		suite.ClaimTaskByID(t, server.URL(), t2)

		body := `{"results":[
			{"taskId":"` + t1 + `","status":"COMPLETED","result":{"ok":true}},
			{"taskId":"` + t2 + `","status":"FAILED","error":"intentional"}
		]}`
		req, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/batch/results", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer dev-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /tasks/batch/results: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 from batch result, got %d", resp.StatusCode)
		}
		resp.Body.Close()

		c1 := sink.Wait(t, t1, 3*time.Second)
		c2 := sink.Wait(t, t2, 3*time.Second)
		if status := suite.TaskTold(c1)["status"]; status != "COMPLETED" {
			t.Errorf("t1 status: want COMPLETED, got %v", status)
		}
		if status := suite.TaskTold(c2)["status"]; status != "FAILED" || c2["error"] != "intentional" {
			t.Errorf("t2: want FAILED/intentional, got status=%v error=%v", status, c2["error"])
		}
	})

	t.Run("Nack max-attempts fires webhook with FAILED+reason", func(t *testing.T) {
		id := createTaskWithHook(t, server.URL(), hookSrv.URL+"/nack/x")
		suite.ClaimTaskByID(t, server.URL(), id)

		nackBody := `{"reason":"fatal-test","delaySeconds":0}`
		req, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/"+id+"/nack", strings.NewReader(nackBody))
		req.Header.Set("Authorization", "Bearer dev-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /nack: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("nack: expected 200, got %d", resp.StatusCode)
		}
		resp.Body.Close()

		c := sink.Wait(t, id, 3*time.Second)
		if status := suite.TaskTold(c)["status"]; status != "FAILED" {
			t.Errorf("status: want FAILED, got %v", status)
		}
		if c["error"] != "fatal-test" {
			t.Errorf("error: want fatal-test, got %v", c["error"])
		}
	})

	t.Run("Reaper LEASE_EXPIRED → DLQ fires webhook", func(t *testing.T) {
		id := createTaskWithHook(t, server.URL(), hookSrv.URL+"/reaper/y")
		// Claim with a 1-second lease; the reaper sweep (2s default
		// interval) will requeue once the lease elapses. MaxAttempts=1
		// from the config means the requeue lands directly in DLQ.
		claimReq, _ := http.NewRequest(http.MethodPost, server.URL()+"/v1/codeq/tasks/claim", strings.NewReader(`{"commands":["GENERATE_MASTER"],"leaseSeconds":1,"waitSeconds":0}`))
		claimReq.Header.Set("Authorization", "Bearer dev-token")
		claimReq.Header.Set("Content-Type", "application/json")
		claimResp, err := http.DefaultClient.Do(claimReq)
		if err != nil {
			t.Fatalf("POST /claim: %v", err)
		}
		if claimResp.StatusCode != http.StatusOK {
			t.Fatalf("claim: expected 200, got %d", claimResp.StatusCode)
		}
		claimResp.Body.Close()
		// Don't submit; let the lease expire and the reaper take over.
		c := sink.Wait(t, id, 8*time.Second)
		if status := suite.TaskTold(c)["status"]; status != "FAILED" {
			t.Errorf("status: want FAILED, got %v", status)
		}
		if c["error"] != "LEASE_EXPIRED" {
			t.Errorf("error: want LEASE_EXPIRED, got %v", c["error"])
		}
	})
}

func createTaskWithHook(t *testing.T, base, hook string) string {
	t.Helper()
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5,"webhook":"` + hook + `"}`
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create task: expected 202, got %d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("create task: no id in response: %+v", out)
	}
	return id
}
