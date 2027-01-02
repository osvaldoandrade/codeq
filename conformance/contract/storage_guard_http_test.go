package contract

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const storageGuardCommand = "storage-guard"

// TestStorageGuardHTTPRefusesCreatesButDrains: on a volume that is too full the server takes
// no new task, and its workers go on. No test fills a volume, so the share that the server
// allows goes down instead, from one start to the next.
func TestStorageGuardHTTPRefusesCreatesButDrains(t *testing.T) {
	t.Parallel()
	settings := node.Basic(t.TempDir() + "/pebble")
	noReserve := int64(0)
	guard := func(share float64) {
		settings.Storage = node.StorageSettings{AdmissionMaxUsedFraction: share, CheckIntervalSeconds: 1, ReserveBytes: &noReserve}
	}
	guard(0.9999)
	srv := suite.StartWith(t, settings)
	ctx := context.Background()
	create := func(n int) (int, string) {
		body := map[string]any{"command": storageGuardCommand, "payload": map[string]int{"n": n}}
		return suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks", "dev-token", body, nil)
	}
	if status, raw := create(1); status != http.StatusAccepted {
		t.Fatalf("create below threshold: %d %s", status, raw)
	}

	srv.Halt()
	guard(0.0001)
	srv.Start()

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks",
		strings.NewReader(`{"command":"`+storageGuardCommand+`","payload":{"n":2}}`))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var refused map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&refused)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || refused["error"] != domain.ErrStorageCapacity.Code || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("create above threshold: %d %v retry=%q", resp.StatusCode, refused, resp.Header.Get("Retry-After"))
	}

	batch := map[string]any{"tasks": []map[string]any{{"command": storageGuardCommand, "payload": map[string]int{"n": 3}}}}
	var batchResp struct {
		Results []struct {
			Error string `json:"error"`
		} `json:"results"`
	}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks/batch", "dev-token", batch, &batchResp); status != http.StatusOK ||
		len(batchResp.Results) != 1 || batchResp.Results[0].Error != domain.ErrStorageCapacity.Code {
		t.Fatalf("batch above threshold: %d %s", status, raw)
	}

	// Workers keep draining: claim and complete the accepted task.
	claim := map[string]any{"commands": []string{storageGuardCommand}, "leaseSeconds": 60}
	var claimed domain.Task
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks/claim", "dev-token", claim, &claimed); status != http.StatusOK {
		t.Fatalf("claim above threshold: %d %s", status, raw)
	}
	result := map[string]any{"status": string(domain.StatusCompleted), "result": map[string]any{"ok": true}}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPost, srv.URL()+"/v1/codeq/tasks/"+claimed.ID+"/result", "dev-token", result, nil); status != http.StatusOK {
		t.Fatalf("complete above threshold: %d %s", status, raw)
	}
	const blocked = "codeq_storage_admission_blocked"
	if srv.Metrics(blocked).Total(blocked, nil) != 1 {
		t.Fatal("storage_admission_blocked gauge not raised")
	}

	srv.Halt()
	guard(0.9999)
	srv.Start()
	if status, raw := create(4); status != http.StatusAccepted {
		t.Fatalf("create after recovery: %d %s", status, raw)
	}
}
