package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The deployment files of the repository are read here the way an operator
// uses them, so that none of them can fall behind the server again.

// validated runs --validate in env and returns the settings it prints.
func validated(t *testing.T, env map[string]string) map[string]any {
	t.Helper()
	stdout, stderr, status := run(t, env, "--validate")
	if status != 0 || stderr != "" {
		t.Fatalf("exit status %d:\n%s", status, stderr)
	}
	return settings(t, stdout)
}

// expect fails the test for every setting that does not have the wanted value.
func expect(t *testing.T, got, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
}

func exampleFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(shipped.Path("deploy", "config", "*.y*ml"))
	if err != nil || len(files) < 2 {
		t.Fatalf("examples = %v, %v; want the ones under deploy/config", files, err)
	}
	return files
}

func TestEveryExampleConfigurationIsValid(t *testing.T) {
	for _, path := range exampleFiles(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			got := validated(t, map[string]string{"CODEQ_CONFIG_PATH": path})
			block, _ := got["persistenceConfig"].(map[string]any)
			if path, _ := block["path"].(string); !strings.HasPrefix(path, "/var/lib/codeq/") {
				t.Errorf("persistenceConfig = %v, want the data directory of the example", block)
			}
		})
	}
}

// An example is worth something when its producer can hand a task to its
// worker. Only what cannot be the same in a test is changed: the port, the
// directories, and the guard that refuses tasks when the disk is nearly full.
func TestEveryExampleConfigurationWorks(t *testing.T) {
	token := func(t *testing.T, block json.RawMessage) string {
		t.Helper()
		var provider struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(block, &provider); err != nil || provider.Token == "" {
			t.Fatalf("the example has no token: %s", block)
		}
		return provider.Token
	}
	for _, path := range exampleFiles(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			cfg, err := config.Check(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Port = 0
			cfg.LocalArtifactsDir = t.TempDir()
			cfg.PersistenceConfig = testConfig(t).PersistenceConfig
			cfg.Storage = config.StorageConfig{}
			r := start(t, WithConfig(cfg))
			status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks", token(t, cfg.ProducerAuthConfig), `{"command":"GENERATE_MASTER","payload":{"n":1}}`)
			if status != http.StatusAccepted {
				t.Fatalf("create: status %d, body %s", status, body)
			}
			status, body = r.call(t, http.MethodPost, "/v1/codeq/tasks/claim", token(t, cfg.WorkerAuthConfig), `{"commands":["GENERATE_MASTER"],"leaseSeconds":60}`)
			if status != http.StatusOK || !strings.Contains(body, "GENERATE_MASTER") {
				t.Fatalf("claim: status %d, body %s; want the task", status, body)
			}
			if err := r.stop(t); err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}
		})
	}
}

func composeFile(t *testing.T, stack, name string) string {
	t.Helper()
	data, err := os.ReadFile(shipped.Path("deploy", "docker-compose", stack, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestTheProductionComposeFileIsValid(t *testing.T) {
	vars := shipped.DotEnv(composeFile(t, "production", ".env.example"))
	got := validated(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	expect(t, got, map[string]any{
		"env": "prod", "logLevel": "info", "logFormat": "json", "defaultLeaseSeconds": 300, "requeueInspectLimit": 200,
		"identityAudience": "codeq-producer", "workerAudience": "codeq-worker", "webhookHmacSecret": "***",
		"producerAuthProvider": "jwks", "workerAuthProvider": "jwks",
	})

	// The variables an operator sets for the stack reach the server.
	vars["CODEQ_LOG_LEVEL"], vars["DEFAULT_LEASE_SECONDS"], vars["REQUEUE_INSPECT_LIMIT"] = "debug", "90", "7"
	got = validated(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	expect(t, got, map[string]any{"logLevel": "debug", "defaultLeaseSeconds": 90, "requeueInspectLimit": 7})
}

func TestTheDevelopmentComposeFilesAreValid(t *testing.T) {
	got := validated(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", nil))
	expect(t, got, map[string]any{"env": "dev", "logLevel": "debug", "logFormat": "text", "producerAuthProvider": "static"})

	// The override that .env.example of the repository is for.
	example, err := os.ReadFile(shipped.Path(".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	got = validated(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", shipped.DotEnv(string(example))))
	expect(t, got, map[string]any{"env": "dev", "tracingEnabled": true})

	for _, node := range []string{"node-a", "node-b", "node-c"} {
		got := validated(t, shipped.Compose(t, composeFile(t, "raft-cluster", "compose.yaml"), node, nil))
		expect(t, got, map[string]any{"env": "dev", "logLevel": "warn", "defaultLeaseSeconds": 60})
		raft, _ := got["raft"].(map[string]any)
		peers, _ := raft["peers"].(map[string]any)
		expect(t, raft, map[string]any{"enabled": true, "selfId": node, "bootstrap": node == "node-a", "muxEnabled": true})
		if len(peers) != 3 {
			t.Errorf("%s: peers = %v, want three", node, peers)
		}
	}
}
