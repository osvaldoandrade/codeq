package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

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

// expectOutboundPolicy fails the test unless the server denies private
// networks to webhooks, or not, as told. Only the development stacks allow
// them: their receivers run next to the server.
func expectOutboundPolicy(t *testing.T, got map[string]any, denyPrivate bool) {
	t.Helper()
	webhooks, _ := got["webhooks"].(map[string]any)
	expect(t, webhooks, map[string]any{"denyPrivateNetworks": denyPrivate})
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
			expectOutboundPolicy(t, got, got["env"] == "prod")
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
	expectOutboundPolicy(t, got, true)

	// The variables an operator sets for the stack reach the server.
	vars["CODEQ_LOG_LEVEL"], vars["DEFAULT_LEASE_SECONDS"], vars["REQUEUE_INSPECT_LIMIT"] = "debug", "90", "7"
	vars["WEBHOOKS_ALLOWED_HOSTS"] = "*.internal.example.com,10.0.0.5"
	// An .env written before the variable existed gets the default.
	delete(vars, "WEBHOOKS_DENY_PRIVATE_NETWORKS")
	got = validated(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	expect(t, got, map[string]any{"logLevel": "debug", "defaultLeaseSeconds": 90, "requeueInspectLimit": 7})
	expectOutboundPolicy(t, got, true)
	webhooks, _ := got["webhooks"].(map[string]any)
	if hosts, _ := webhooks["allowedHosts"].([]any); len(hosts) != 2 {
		t.Errorf("webhooks = %v, want the two allowed hosts", webhooks)
	}
}

func TestTheDevelopmentComposeFilesAreValid(t *testing.T) {
	got := validated(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", nil))
	expect(t, got, map[string]any{"env": "dev", "logLevel": "debug", "logFormat": "text", "producerAuthProvider": "static"})
	expectOutboundPolicy(t, got, false)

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
		expectOutboundPolicy(t, got, false)
		raft, _ := got["raft"].(map[string]any)
		peers, _ := raft["peers"].(map[string]any)
		expect(t, raft, map[string]any{"enabled": true, "selfId": node, "bootstrap": node == "node-a", "muxEnabled": true})
		if len(peers) != 3 {
			t.Errorf("%s: peers = %v, want three", node, peers)
		}
	}
}

// None of the files writes fsyncOnCommit. So the server decides: a single node
// does not wait for the disk, and whoever adds Raft to a file gets a cluster
// that keeps what it acknowledges.
func TestTheShippedFilesLeaveTheSyncToTheServer(t *testing.T) {
	waits := func(t *testing.T, env map[string]string, want bool) {
		t.Helper()
		block, _ := validated(t, env)["persistenceConfig"].(map[string]any)
		expect(t, block, map[string]any{"fsyncOnCommit": want})
	}
	leaves := func(t *testing.T, env map[string]string) {
		t.Helper()
		waits(t, env, false)
		env["RAFT_ENABLED"], env["RAFT_SELF_ID"], env["RAFT_BIND_ADDR"] = "true", "node-1", "127.0.0.1:7000"
		waits(t, env, true)
	}
	t.Run("chart", func(t *testing.T) { leaves(t, chart(t)) })
	t.Run("local-dev", func(t *testing.T) {
		leaves(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", nil))
	})
	t.Run("production", func(t *testing.T) {
		vars := shipped.DotEnv(composeFile(t, "production", ".env.example"))
		leaves(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	})
	for _, path := range exampleFiles(t) {
		t.Run(filepath.Base(path), func(t *testing.T) { leaves(t, map[string]string{"CODEQ_CONFIG_PATH": path}) })
	}
	t.Run("raft-cluster", func(t *testing.T) {
		waits(t, shipped.Compose(t, composeFile(t, "raft-cluster", "compose.yaml"), "node-a", nil), true)
	})
}

// render renders the Helm chart of the repository and returns the manifests, or
// what helm says when it refuses to. A machine without helm skips the test,
// except in CI, where a check that does not run would look like one that passes.
func render(t *testing.T, args ...string) (manifests, refusal string) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("helm is needed to check the chart: %v", err)
		}
		t.Skip("helm is not installed; the chart is not checked")
	}
	rendered, err := exec.CommandContext(t.Context(), helm, append([]string{"template", "codeq", shipped.Path("helm", "codeq")}, args...)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return "", string(exit.Stderr)
		}
		t.Fatalf("helm template: %v", err)
	}
	return string(rendered), ""
}

// chart renders the chart and returns the environment of its container.
func chart(t *testing.T, args ...string) map[string]string {
	t.Helper()
	manifests, refusal := render(t, args...)
	if refusal != "" {
		t.Fatalf("helm template: %s", refusal)
	}
	return shipped.Container(t, manifests)
}

// The server of the chart runs with the values of the chart: all of them are
// in the ConfigMap, and the deployment tells the server where that is.
func TestTheChartConfiguresTheServer(t *testing.T) {
	env := chart(t)
	if env["CODEQ_CONFIG_PATH"] == "" {
		t.Fatal("the deployment does not set CODEQ_CONFIG_PATH")
	}
	got := validated(t, env)

	data, err := os.ReadFile(shipped.Path("helm", "codeq", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Config      map[string]any `yaml:"config"`
		Persistence struct {
			Pebble struct {
				Path string `yaml:"path"`
			} `yaml:"pebble"`
		} `yaml:"persistence"`
	}
	if err := yaml.Unmarshal(data, &values); err != nil || len(values.Config) < 20 {
		t.Fatalf("values.yaml: %v, %v", values, err)
	}
	expect(t, got, values.Config)
	block, _ := got["persistenceConfig"].(map[string]any)
	expect(t, block, map[string]any{"path": values.Persistence.Pebble.Path})

	// A value that differs from every default can only come from the chart.
	args := []string{"--set", "persistence.pebble.path=/data/pebble"}
	want := map[string]any{}
	for key, value := range values.Config {
		switch value := value.(type) {
		case int:
			want[key] = value + 1
		case bool:
			want[key] = !value
		default:
			continue // text has rules of its own
		}
		changed, err := json.Marshal(want[key])
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "--set", "config."+key+"="+string(changed))
	}
	got = validated(t, chart(t, args...))
	expect(t, got, want)
	block, _ = got["persistenceConfig"].(map[string]any)
	expect(t, block, map[string]any{"path": "/data/pebble"})
}

// The chart does not write allowProducerAsWorker any more, and a release that
// has it on hears what to do instead of losing it without a word. The default of
// an older chart, which helm upgrade --reuse-values keeps, is in no file to
// delete it from: true in v0.5.x, false in v0.6.0. So false is accepted.
func TestTheChartRefusesAllowProducerAsWorkerWhenItIsOn(t *testing.T) {
	for _, set := range []string{"--set", "--set-string"} {
		_, refusal := render(t, set, "config.allowProducerAsWorker=true")
		for _, part := range []string{"config.allowProducerAsWorker was removed in v0.7.0", "worker scopes", "eventTypes", "delete this value or set it to false", "UPGRADING.md"} {
			if !strings.Contains(refusal, part) {
				t.Errorf("%s: helm refuses true with %q, want it to say %q", set, refusal, part)
			}
		}
		validated(t, chart(t, set, "config.allowProducerAsWorker=false"))
	}
}

// The chart has no value for the settings of the deprecated worker subscriptions.
// The defaults of an older chart, which helm upgrade --reuse-values keeps, are in
// no file to delete them from, so they must not make the server warn. A value
// that an operator chose still reaches the server, which names the setting.
func TestTheChartWritesTheSubscriptionSettingsOfAnOperatorOnly(t *testing.T) {
	const minimum, cleanup = "subscriptionMinIntervalSeconds", "subscriptionCleanupIntervalSeconds"
	older := writeFile(t, "config: {"+minimum+": 5, "+cleanup+": 60}\n")
	validated(t, chart(t, "-f", older))

	env := chart(t, "-f", older, "--set", "config."+minimum+"=7", "--set", "config."+cleanup+"=300")
	stdout, stderr, status := run(t, env, "--validate")
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if status != 0 || len(lines) != 2 ||
		!strings.HasPrefix(lines[0], `[WARN] configuration key "`+minimum+`" `) ||
		!strings.HasPrefix(lines[1], `[WARN] configuration key "`+cleanup+`" `) {
		t.Fatalf("exit status %d, standard error:\n%s\nwant 0 and one warning about each setting", status, stderr)
	}
	expect(t, settings(t, stdout), map[string]any{minimum: 7, cleanup: 300})
}

func TestTheChartInProduction(t *testing.T) {
	production := []string{
		"--set", "config.env=prod",
		"--set", "config.identityServiceUrl=https://id.example.com",
		"--set", "config.identityAudience=my-producers",
		"--set", "config.workerJwksUrl=https://id.example.com/.well-known/jwks.json",
		"--set", "config.workerIssuer=https://id.example.com",
		"--set", "config.logLevel=warn",
		"--set", "config.logFormat=text",
	}
	// The secret comes from the Secret, through a variable, or without one
	// from the file. Its characters mean something to YAML.
	const secret = `a: "b" #c`
	for name, enabled := range map[string]string{"with a Secret": "true", "without": "false"} {
		t.Run(name, func(t *testing.T) {
			env := chart(t, append(production, "--set", "secrets.enabled="+enabled, "--set-string", "secrets.webhookHmacSecret="+secret)...)
			expect(t, validated(t, env), map[string]any{
				"env": "prod", "identityServiceUrl": "https://id.example.com", "identityAudience": "my-producers",
				"workerIssuer": "https://id.example.com", "logLevel": "warn", "logFormat": "text",
				"producerAuthProvider": "jwks", "workerAuthProvider": "jwks", "webhookHmacSecret": "***",
			})
			expectOutboundPolicy(t, validated(t, env), true)
			if got := env["WEBHOOK_HMAC_SECRET"]; enabled == "true" && got != secret {
				t.Errorf("WEBHOOK_HMAC_SECRET = %q, want %q", got, secret)
			}
		})
	}

	// What an operator puts in extraEnv wins over the file, as before.
	env := chart(t, "--set", "extraEnv[0].name=LOG_LEVEL", "--set", "extraEnv[0].value=error")
	expect(t, validated(t, env), map[string]any{"logLevel": "error", "env": "dev"})

	// Without the settings of an identity provider prod does not start, and
	// says so before it is deployed.
	_, stderr, status := run(t, chart(t, "--set", "config.env=prod"), "--validate")
	if status != 1 || !strings.Contains(stderr, "workerJwksUrl is required in prod") {
		t.Errorf("exit status %d, errors:\n%s\nwant the missing settings", status, stderr)
	}
}
