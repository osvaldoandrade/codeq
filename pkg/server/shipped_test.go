package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
		if !reflect.DeepEqual(got[key], value) {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
}

// expectConsole fails the test unless the server serves the web console, or
// not, as told.
func expectConsole(t *testing.T, got map[string]any, enabled bool) {
	t.Helper()
	expect(t, got, map[string]any{"console": map[string]any{"enabled": enabled}})
}

// expectOutboundPolicy fails the test unless the server denies private
// networks to webhooks, or not, as told. Only the development stacks allow
// them: their receivers run next to the server.
func expectOutboundPolicy(t *testing.T, got map[string]any, denyPrivate bool) {
	t.Helper()
	webhooks, _ := got["webhooks"].(map[string]any)
	expect(t, webhooks, map[string]any{"denyPrivateNetworks": denyPrivate})
}

// callbacksHaveADay are the settings with which a result callback is sent for 24
// hours. A file that people start from and that limits the attempts takes that away
// from them without a word.
var callbacksHaveADay = map[string]any{"resultWebhookMaxAttempts": 0, "resultWebhookMaxBackoffSeconds": 1800, "resultWebhookWindowSeconds": 86400}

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
			expect(t, got, callbacksHaveADay)
		})
	}
}

// An example is worth something when its producer can hand a task to its
// worker.
func TestEveryExampleConfigurationWorks(t *testing.T) {
	for _, path := range exampleFiles(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			cfg, err := config.Check(path)
			if err != nil {
				t.Fatal(err)
			}
			passesATask(t, cfg)
		})
	}
}

// passesATask runs a server with the fixed tokens of a configuration, creates a
// task with the one and claims it with the other. Only what cannot be the same
// in a test is changed: the ports, the directories, and the guard that refuses
// tasks when the disk is nearly full.
func passesATask(t *testing.T, cfg *config.Config) {
	t.Helper()
	token := func(block json.RawMessage) string {
		var provider struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(block, &provider); err != nil || provider.Token == "" {
			t.Fatalf("the example has no token: %s", block)
		}
		return provider.Token
	}
	cfg.Port = 0
	for _, addr := range []*string{&cfg.WorkerStreamAddr, &cfg.ProducerStreamAddr} {
		if *addr != "" {
			*addr = "127.0.0.1:0"
		}
	}
	cfg.PersistenceConfig = testConfig(t).PersistenceConfig
	cfg.Storage = config.StorageConfig{}
	r := start(t, WithConfig(cfg))
	status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks", token(cfg.ProducerAuthConfig), `{"command":"GENERATE_MASTER","payload":{"n":1}}`)
	if status != http.StatusAccepted {
		t.Fatalf("create: status %d, body %s", status, body)
	}
	status, body = r.call(t, http.MethodPost, "/v1/codeq/tasks/claim", token(cfg.WorkerAuthConfig), `{"commands":["GENERATE_MASTER"],"leaseSeconds":60}`)
	if status != http.StatusOK || !strings.Contains(body, "GENERATE_MASTER") {
		t.Fatalf("claim: status %d, body %s; want the task", status, body)
	}
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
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

// expectStreams fails the test unless the server of a stack listens for HTTP and for both
// streams, and Docker publishes just these ports, at the wanted ones of the machine.
func expectStreams(t *testing.T, got map[string]any, stack, service string, published map[string]string) {
	t.Helper()
	expect(t, got, map[string]any{"port": 8080, "workerStreamAddr": ":9091", "producerStreamAddr": ":9092"})
	if ports := shipped.Published(t, composeFile(t, stack, "compose.yaml"), service, nil); !maps.Equal(ports, published) {
		t.Errorf("%s publishes the ports %v of %s, want %v", stack, ports, service, published)
	}
}

func TestTheProductionComposeFileIsValid(t *testing.T) {
	vars := shipped.DotEnv(composeFile(t, "production", ".env.example"))
	got := validated(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	expect(t, got, map[string]any{
		"env": "prod", "logLevel": "info", "logFormat": "json", "defaultLeaseSeconds": 300, "requeueInspectLimit": 200,
		"identityAudience": "codeq-producer", "workerAudience": "codeq-worker", "webhookHmacSecret": "***",
		"producerAuthProvider": "jwks", "workerAuthProvider": "jwks",
	})
	expectStreams(t, got, "production", "codeq", map[string]string{"8080": "8080", "9091": "9091", "9092": "9092"})
	expectOutboundPolicy(t, got, true)
	expectConsole(t, got, false)

	// The variables an operator sets for the stack reach the server.
	vars["CODEQ_LOG_LEVEL"], vars["DEFAULT_LEASE_SECONDS"], vars["REQUEUE_INSPECT_LIMIT"] = "debug", "90", "7"
	vars["CONSOLE_ENABLED"] = "true"
	vars["WEBHOOKS_ALLOWED_HOSTS"] = "*.internal.example.com,10.0.0.5"
	// An .env written before the variable existed gets the default.
	delete(vars, "WEBHOOKS_DENY_PRIVATE_NETWORKS")
	got = validated(t, shipped.Compose(t, composeFile(t, "production", "compose.yaml"), "codeq", vars))
	expect(t, got, map[string]any{"logLevel": "debug", "defaultLeaseSeconds": 90, "requeueInspectLimit": 7})
	expectOutboundPolicy(t, got, true)
	expectConsole(t, got, true)
	webhooks, _ := got["webhooks"].(map[string]any)
	if hosts, _ := webhooks["allowedHosts"].([]any); len(hosts) != 2 {
		t.Errorf("webhooks = %v, want the two allowed hosts", webhooks)
	}
}

func TestTheDevelopmentComposeFilesAreValid(t *testing.T) {
	got := validated(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", nil))
	expect(t, got, map[string]any{"env": "dev", "logLevel": "debug", "logFormat": "text", "producerAuthProvider": "static"})
	expectStreams(t, got, "local-dev", "codeq", map[string]string{"8080": "8080", "9091": "9091", "9092": "9092"})
	expectOutboundPolicy(t, got, false)
	expectConsole(t, got, true)

	// The override that .env.example of the repository is for.
	example, err := os.ReadFile(shipped.Path(".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	got = validated(t, shipped.Compose(t, composeFile(t, "local-dev", "compose.yaml"), "codeq", shipped.DotEnv(string(example))))
	expect(t, got, map[string]any{"env": "dev", "tracingEnabled": true})

	for node, published := range map[string]map[string]string{
		"node-a": {"8080": "8080", "9091": "9091", "9092": "9092"},
		"node-b": {"8080": "8081", "9091": "9191", "9092": "9192"},
		"node-c": {"8080": "8082", "9091": "9291", "9092": "9292"},
	} {
		got := validated(t, shipped.Compose(t, composeFile(t, "raft-cluster", "compose.yaml"), node, nil))
		expect(t, got, map[string]any{"env": "dev", "logLevel": "warn", "defaultLeaseSeconds": 60})
		expectStreams(t, got, "raft-cluster", node, published)
		// A node that does not lead sends clients to the leader, and they are on this machine.
		expect(t, got, map[string]any{
			"workerStreamAdvertiseAddr":   "localhost:" + published["9091"],
			"producerStreamAdvertiseAddr": "localhost:" + published["9092"],
		})
		expectOutboundPolicy(t, got, false)
		raft, _ := got["raft"].(map[string]any)
		peers, _ := raft["peers"].(map[string]any)
		expect(t, raft, map[string]any{"enabled": true, "selfId": node, "bootstrap": node == "node-a", "muxEnabled": true, "allowInsecure": true})
		if len(peers) != 3 {
			t.Errorf("%s: peers = %v, want three", node, peers)
		}
	}
}

// Docker kills a container ten seconds after it has told it to stop, unless the file
// gives it longer. A server needs its whole grace period when a worker is slow.
func TestTheComposeFilesLetTheServerStop(t *testing.T) {
	for stack, servers := range map[string][]string{"production": {"codeq"}, "local-dev": {"codeq"}, "raft-cluster": {"node-a", "node-b", "node-c"}} {
		file := composeFile(t, stack, "compose.yaml")
		for _, server := range servers {
			if got := shipped.StopGracePeriod(t, file, server); got <= config.DefaultGracePeriodSeconds*time.Second {
				t.Errorf("%s: Docker kills %s after %s, and it can take %d s to stop", stack, server, got, config.DefaultGracePeriodSeconds)
			}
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
	t.Run("chart with values-raft.yaml", func(t *testing.T) {
		waits(t, chart(t, "--values", shipped.Path("helm", "codeq", "values-raft.yaml")), true)
	})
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

// mounted returns the files and directories of the repository that a service of a
// compose file sees, by their path in the container. It fails the test for one that
// does not exist: docker compose would make an empty directory of it.
func mounted(t *testing.T, stack, service string) map[string]string {
	t.Helper()
	var file struct {
		Services map[string]struct {
			Volumes []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeFile(t, stack, "compose.yaml")), &file); err != nil {
		t.Fatal(err)
	}
	found := make(map[string]string)
	for _, volume := range file.Services[service].Volumes {
		source, rest, _ := strings.Cut(volume, ":")
		if !strings.HasPrefix(source, ".") {
			continue // a volume of Docker
		}
		target, _, _ := strings.Cut(rest, ":")
		found[target] = shipped.Path("deploy", "docker-compose", stack, source)
		if _, err := os.Stat(found[target]); err != nil {
			t.Errorf("%s of %s: %v", service, stack, err)
		}
	}
	return found
}

// inContainer returns the file of the repository that has the path in a container
// with these mounts.
func inContainer(t *testing.T, mounts map[string]string, path string) string {
	t.Helper()
	for target, source := range mounts {
		if rest, inside := strings.CutPrefix(path, target); inside {
			return filepath.Join(source, rest)
		}
	}
	t.Errorf("nothing is mounted at %s", path)
	return ""
}

// The Prometheus and the Grafana of the development stack have the alert rules and
// the dashboard of deploy/observability.
func TestTheDevelopmentStackLoadsTheRulesAndTheDashboard(t *testing.T) {
	const stack = "local-dev"
	read := func(path string, into any) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, into); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	prometheus := mounted(t, stack, "prometheus")
	var settings struct {
		RuleFiles []string `yaml:"rule_files"`
	}
	read(inContainer(t, prometheus, "/etc/prometheus/prometheus.yml"), &settings)
	if len(settings.RuleFiles) != 1 || inContainer(t, prometheus, "/etc/prometheus/"+settings.RuleFiles[0]) != shipped.Path("deploy", "observability", "alerting-rules.yml") {
		t.Errorf("Prometheus loads %q from %v", settings.RuleFiles, prometheus)
	}

	grafana := mounted(t, stack, "grafana")
	var provisioned struct {
		Providers []struct {
			Options struct {
				Path string `yaml:"path"`
			} `yaml:"options"`
		} `yaml:"providers"`
	}
	read(filepath.Join(inContainer(t, grafana, "/etc/grafana/provisioning"), "dashboards", "dashboards.yml"), &provisioned)
	if len(provisioned.Providers) != 1 {
		t.Fatalf("Grafana has %d sources of dashboards", len(provisioned.Providers))
	}
	dashboards, err := filepath.Glob(filepath.Join(inContainer(t, grafana, provisioned.Providers[0].Options.Path), "*.json"))
	if err != nil || len(dashboards) != 1 || dashboards[0] != shipped.Path("deploy", "observability", "dashboard.json") {
		t.Errorf("Grafana loads the dashboards %q, %v", dashboards, err)
	}
}

// render renders the Helm chart of the repository for a release of the given name
// and returns the manifests, or what helm says when it refuses to. A machine
// without helm skips the test, except in CI, where a check that does not run would
// look like one that passes.
func render(t *testing.T, release string, args []string) (manifests, refusal string) {
	t.Helper()
	return renderChart(t, release, shipped.Path("helm", "codeq"), args)
}

func renderChart(t *testing.T, release, chart string, args []string) (manifests, refusal string) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("helm is needed to check the chart: %v", err)
		}
		t.Skip("helm is not installed; the chart is not checked")
	}
	rendered, err := exec.CommandContext(t.Context(), helm, append([]string{"template", release, chart}, args...)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return "", string(exit.Stderr)
		}
		t.Fatalf("helm template: %v", err)
	}
	return string(rendered), ""
}

// notesOf returns what helm install says at the end. helm template leaves that out, so
// this renders a copy of the chart that has the text in a ConfigMap too.
func notesOf(t *testing.T, args ...string) string {
	t.Helper()
	chart := t.TempDir()
	if err := os.CopyFS(chart, os.DirFS(shipped.Path("helm", "codeq"))); err != nil {
		t.Fatal(err)
	}
	const object = `{"kind": "ConfigMap", "metadata": {"name": "notes"}, "data": {"text": {{ tpl (.Files.Get "notes.txt") . | toJson }}}}`
	if err := errors.Join(
		os.Rename(filepath.Join(chart, "templates", "NOTES.txt"), filepath.Join(chart, "notes.txt")),
		os.WriteFile(filepath.Join(chart, "templates", "notes.yaml"), []byte(object), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	manifests, refusal := renderChart(t, "codeq", chart, withProducers(args))
	if refusal != "" {
		t.Fatalf("the notes for %v: %s", args, refusal)
	}
	return fmt.Sprint(at(chartObjects(t, manifests)["ConfigMap/notes"], "data", "text"))
}

// identityProvider signs the tokens of the producers wherever a test does not say
// otherwise: the chart installs nothing without one.
const identityProvider = "https://issuer.example.com"

// withProducers returns args with an identity provider for the producers before them. An
// empty config.identityServiceUrl among args takes it away.
func withProducers(args []string) []string {
	return append([]string{"--set", "config.identityServiceUrl=" + identityProvider}, args...)
}

// manifestsOf returns the manifests of a release of the chart.
func manifestsOf(t *testing.T, release string, args ...string) string {
	t.Helper()
	manifests, refusal := render(t, release, withProducers(args))
	if refusal != "" {
		t.Fatalf("helm template %s %v: %s", release, args, refusal)
	}
	return manifests
}

// refusalOf returns what helm says when the chart refuses args. It fails the test
// when the chart accepts them.
func refusalOf(t *testing.T, args ...string) string {
	t.Helper()
	_, refusal := render(t, "codeq", withProducers(args))
	if refusal == "" {
		t.Fatalf("helm template %v: the chart accepts it", args)
	}
	return refusal
}

// chart returns the environment of the server in the first pod of the Helm
// chart, which is the only one unless args say otherwise.
func chart(t *testing.T, args ...string) map[string]string {
	t.Helper()
	return shipped.Pods(t, manifestsOf(t, "codeq", args...))["codeq-0"]
}

// The server of the chart runs with the values of the chart: all of them are
// in the ConfigMap, and the pod tells the server where that is.
func TestTheChartConfiguresTheServer(t *testing.T) {
	env := chart(t)
	if env["CODEQ_CONFIG_PATH"] == "" {
		t.Fatal("the pod does not set CODEQ_CONFIG_PATH")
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
	if err := yaml.Unmarshal(data, &values); err != nil || len(values.Config) < 15 {
		t.Fatalf("values.yaml: %v, %v", values, err)
	}
	values.Config["identityServiceUrl"] = identityProvider
	expect(t, got, values.Config)
	expect(t, got, callbacksHaveADay)
	block, _ := got["persistenceConfig"].(map[string]any)
	expect(t, block, map[string]any{"path": values.Persistence.Pebble.Path})

	// A value that differs from every default can only come from the chart. The server
	// warns about another allowedClockSkewSeconds, because that setting does nothing.
	delete(values.Config, "allowedClockSkewSeconds")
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

// The chart writes the group of the console only for a release that sets it: a
// server before v0.9.0 does not start with a group it does not know.
func TestTheChartTurnsTheConsoleOnWhenAskedTo(t *testing.T) {
	env := chart(t)
	file, err := os.ReadFile(env["CODEQ_CONFIG_PATH"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(file), "console") {
		t.Errorf("without the value the configuration file of the chart is\n%s", file)
	}
	expectConsole(t, validated(t, env), false)
	expectConsole(t, validated(t, chart(t, "--set", "config.console.enabled=true")), true)
}

// The chart does not write allowProducerAsWorker any more, and a release that
// has it on hears what to do instead of losing it without a word. The default of
// an older chart, which helm upgrade --reuse-values keeps, is in no file to
// delete it from: true in v0.5.x, false in v0.6.0. So false is accepted.
func TestTheChartRefusesAllowProducerAsWorkerWhenItIsOn(t *testing.T) {
	for _, set := range []string{"--set", "--set-string"} {
		refusal := refusalOf(t, set, "config.allowProducerAsWorker=true")
		for _, part := range []string{"config.allowProducerAsWorker was removed in v0.7.0", "worker scopes", "eventTypes", "delete this value or set it to false", "UPGRADING.md"} {
			if !strings.Contains(refusal, part) {
				t.Errorf("%s: helm refuses true with %q, want it to say %q", set, refusal, part)
			}
		}
		validated(t, chart(t, set, "config.allowProducerAsWorker=false"))
	}
}

// The server does not start with a setting of the worker subscriptions, whatever
// its value. The charts up to v0.7.0 had both, so an operator may have them in a
// copy of those values. The chart refuses them before Helm stops the server.
func TestTheChartRefusesTheSettingsOfWorkerSubscriptions(t *testing.T) {
	for _, setting := range []string{"config.subscriptionMinIntervalSeconds", "config.subscriptionCleanupIntervalSeconds"} {
		for _, value := range []string{"5", "60", "null"} {
			refusal := refusalOf(t, "--set", setting+"="+value)
			for _, part := range []string{setting + " was removed in v0.9.0", "whatever its value", "delete it", "UPGRADING.md"} {
				if !strings.Contains(refusal, part) {
					t.Errorf("%s=%s: helm refuses it with %q, want it to say %q", setting, value, refusal, part)
				}
			}
		}
	}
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
	// The secret goes through a Secret, never through the ConfigMap. Its
	// characters mean something to YAML.
	const secret = `a: "b" #c`
	manifests := manifestsOf(t, "codeq", append(production, "--set-string", "secrets.webhookHmacSecret="+secret)...)
	if strings.Contains(manifests, secret) {
		t.Error("the manifests have the secret in plain text")
	}
	env := shipped.Pods(t, manifests)["codeq-0"]
	got := validated(t, env)
	expect(t, got, map[string]any{
		"env": "prod", "identityServiceUrl": "https://id.example.com", "identityAudience": "my-producers",
		"workerIssuer": "https://id.example.com", "logLevel": "warn", "logFormat": "text",
		"producerAuthProvider": "jwks", "workerAuthProvider": "jwks", "webhookHmacSecret": "***",
	})
	expectOutboundPolicy(t, got, true)
	if got := env["WEBHOOK_HMAC_SECRET"]; got != secret {
		t.Errorf("WEBHOOK_HMAC_SECRET = %q, want %q", got, secret)
	}

	// What an operator puts in extraEnv wins over the file, as before.
	env = chart(t, "--set", "extraEnv[0].name=LOG_LEVEL", "--set", "extraEnv[0].value=error")
	expect(t, validated(t, env), map[string]any{"logLevel": "error", "env": "dev"})

	// Without the settings of an identity provider prod does not start, and
	// says so before it is deployed.
	_, stderr, status := run(t, chart(t, "--set", "config.env=prod"), "--validate")
	if status != 1 || !strings.Contains(stderr, "workerJwksUrl is required in prod") {
		t.Errorf("exit status %d, errors:\n%s\nwant the missing settings", status, stderr)
	}
}
