package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// asServer turns this test binary into a server binary; see TestMain.
const asServer = "CODEQ_TEST_AS_SERVER"

// TestMain lets a test run the test binary as cmd/server: what the test sees
// of it, the exit status, the two outputs and the log lines, is what an
// operator sees.
func TestMain(m *testing.M) {
	if os.Getenv(asServer) != "" {
		Main()
	}
	os.Exit(m.Run())
}

// binary returns a server binary with args. It finds env in its environment
// and nothing else, as it would in a container, and runs in an empty
// directory.
func binary(t *testing.T, env map[string]string, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, args...)
	cmd.Dir = t.TempDir()
	// Under -cover the binary writes its counters to GOCOVERDIR when it ends,
	// and complains on the standard error when it has none.
	cmd.Env = []string{asServer + "=1", "GOCOVERDIR=" + t.TempDir()}
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	return cmd
}

// run runs a server binary to its end.
func run(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	cmd := binary(t, env, args...)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run the server binary: %v", err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// writeFile writes a configuration file and returns its path.
func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settings reads the YAML that --validate prints.
func settings(t *testing.T, output string) map[string]any {
	t.Helper()
	var s map[string]any
	if err := yaml.Unmarshal([]byte(output), &s); err != nil {
		t.Fatalf("the output is not YAML: %v\n%s", err, output)
	}
	return s
}

// The server it describes could not start here: its ports are taken and its
// data directory lies below a file. Checking the configuration does not
// notice, because it opens nothing.
func TestValidatePrintsTheEffectiveConfiguration(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	directory := t.TempDir()
	blocked := filepath.Join(directory, "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	persistence, err := json.Marshal(map[string]any{"path": filepath.Join(blocked, "pebble"), "numShards": 2})
	if err != nil {
		t.Fatal(err)
	}
	file := writeFile(t, `
port: 8181
defaultLeaseSeconds: 77
webhookHmacSecret: file-SECRET
workerStreamAddr: "`+taken.Addr().String()+`"
producerAuthProvider: static
producerAuthConfig: {token: producer-SECRET}
workerAuthProvider: static
workerAuthConfig: '"worker-SECRET"'
`)
	stdout, stderr, status := run(t, map[string]string{
		"CODEQ_CONFIG_PATH":        file,
		"PORT":                     strings.TrimPrefix(taken.Addr().String(), "127.0.0.1:"),
		"PERSISTENCE_CONFIG":       string(persistence),
		"IDENTITY_SERVICE_API_KEY": "variable-SECRET",
		"CODEQ_ENV":                "prod",
	}, "--validate")
	// The one setting without an effect gets a warning.
	if status != 0 || !strings.HasPrefix(stderr, `[WARN] configuration key "identityServiceApiKey" `) || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("exit status %d, standard error %q; want 0 and one warning about identityServiceApiKey", status, stderr)
	}
	if strings.Contains(stdout+stderr, "SECRET") {
		t.Errorf("the output holds a secret:\n%s%s", stdout, stderr)
	}
	got := settings(t, stdout)
	for key, want := range map[string]any{
		"port":                  taken.Addr().(*net.TCPAddr).Port, // the variable over the file
		"env":                   "prod",                           // the variable
		"defaultLeaseSeconds":   77,                               // the file
		"requeueInspectLimit":   200,                              // the default
		"webhookHmacSecret":     "***",
		"identityServiceApiKey": "***",
		"producerAuthConfig":    "***",
		"workerAuthConfig":      "***",
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	block, _ := got["persistenceConfig"].(map[string]any)
	if block["path"] != filepath.Join(blocked, "pebble") || block["numShards"] != 2 || block["fsyncOnCommit"] != false {
		t.Errorf("persistenceConfig = %v, want the variable and the defaults", got["persistenceConfig"])
	}
}

func TestValidateReportsEveryErrorAndExitsWithOne(t *testing.T) {
	file := writeFile(t, `
prot: 8080
cluster: {enabled: true}
logLevel: verbose
persistenceConfig: {path: /data, fsyncOnComit: true}
producerAuthProvider: jwsk
workerAuthConfig: hunter2
raft: {enabled: true, selfId: a, bindAddr: "127.0.0.1:7000", heartbeatMS: 250}
`)
	stdout, stderr, status := run(t, map[string]string{
		"CODEQ_CONFIG_PATH":    file,
		"CODEQ_ENV":            "production",
		"MEMORY_LIMIT_BYTES":   "2Gi",
		"PRODUCER_AUTH_CONFIG": `{"token":"hunter2"`,
	}, "--validate")
	if status != 1 || stdout != "" {
		t.Fatalf("exit status %d, standard output %q; want 1 and nothing", status, stdout)
	}
	if strings.Contains(stderr, "hunter2") {
		t.Errorf("an error repeats a secret:\n%s", stderr)
	}
	want := []string{
		`line 2: unknown key "prot"`,
		`configuration key "cluster" was removed in v0.6.0`,
		"line 7: not valid JSON",
		"environment variable PRODUCER_AUTH_CONFIG: not valid JSON",
		`environment variable MEMORY_LIMIT_BYTES: "2Gi" is not a whole number`,
		`logLevel "verbose" is not debug, info, warn or error`,
		`env "production" is not dev or prod`,
		"workerJwksUrl is required in prod",
		"workerIssuer is required in prod",
		"webhookHmacSecret is required in prod",
		`unknown key "persistenceConfig.fsyncOnComit"`,
		`producerAuthProvider "jwsk": unknown auth provider`,
		"raft timings: LeaderLeaseTimeout",
	}
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if len(lines) != len(want) {
		t.Errorf("got %d lines, want %d", len(lines), len(want))
	}
	for _, part := range want {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "[ERROR] ") && strings.Contains(line, part) }) {
			t.Errorf("no error line has %q", part)
		}
	}
	if t.Failed() {
		t.Log(stderr)
	}
}

// identity is what a configuration file has to say about the producers at least.
const identity = "identityServiceUrl: https://id.example.com\nidentityAudience: codeq-producer\n"

// No identity service is built in. A configuration that does not say who signs the
// tokens of producers stops the start, in dev too and before anything is opened, and
// the message names each setting that would do.
func TestAServerNeedsAnIdentityProvider(t *testing.T) {
	directory := t.TempDir()
	const others = "identityAudience: codeq-producer\nwebhookHmacSecret: s\nworkerAuthProvider: static\nworkerAuthConfig: {token: w}\n"
	for _, env := range []string{"dev", "prod"} {
		data := filepath.Join(directory, env)
		file := others + "env: " + env + "\nproducerStreamAddr: \"127.0.0.1:0\"\npersistenceConfig: {path: " + data + "}\n"
		for first, args := range map[string][]string{"[ERROR] ": {"--validate"}, "[ERROR] init app: ": nil} {
			_, stderr, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, file)}, args...)
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			last := lines[len(lines)-1]
			if status != 1 || strings.Count(stderr, "[ERROR]") != 1 || !strings.HasPrefix(last, first+"identityServiceUrl is required, or identityJwksUrl with identityIssuer: ") || !strings.Contains(last, "producerAuthProvider, such as static") {
				t.Errorf("%s %q: exit status %d, errors:\n%s\nwant 1 and one error with the settings to choose from", env, args, status, stderr)
			}
		}
		if _, err := os.Stat(data); !os.IsNotExist(err) {
			t.Errorf("%s: the data directory was opened before the configuration was refused (stat: %v)", env, err)
		}
		for _, enough := range []string{
			"identityServiceUrl: https://id.example.com\n",
			"identityJwksUrl: https://id.example.com/jwks\nidentityIssuer: https://id.example.com\n",
			"producerAuthProvider: static\nproducerAuthConfig: {token: p}\n",
		} {
			if _, stderr, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, file+enough)}, "--validate"); status != 0 {
				t.Errorf("%s with %q: exit status %d, errors:\n%s\nwant 0", env, enough, status, stderr)
			}
		}
	}
}

// withProducerAsWorker returns the environments of a server that has
// allowProducerAsWorker, which v0.7.0 removed, set to value: in its file, and as
// a variable. The file also holds more. The key is what a message calls it.
func withProducerAsWorker(t *testing.T, value, more string) map[string]map[string]string {
	t.Helper()
	file := "defaultLeaseSeconds: 77\n" + identity + more
	return map[string]map[string]string{
		`configuration key "allowProducerAsWorker"`:       {"CODEQ_CONFIG_PATH": writeFile(t, file+"allowProducerAsWorker: "+value+"\n")},
		`environment variable "ALLOW_PRODUCER_AS_WORKER"`: {"CODEQ_CONFIG_PATH": writeFile(t, file), "ALLOW_PRODUCER_AS_WORKER": value},
	}
}

// A deprecated setting gives one line on the standard error and changes neither
// the output nor the exit status.
func TestValidateNamesTheDeprecatedSettings(t *testing.T) {
	for place, env := range withProducerAsWorker(t, "false", "") {
		stdout, stderr, status := run(t, env, "--validate")
		if status != 0 || settings(t, stdout)["defaultLeaseSeconds"] != 77 {
			t.Errorf("%s: exit status %d, output:\n%s\nwant 0 and the configuration", place, status, stdout)
		}
		if want := "[WARN] " + place + " was removed in v0.7.0: "; !strings.HasPrefix(stderr, want) || strings.Count(stderr, "\n") != 1 {
			t.Errorf("%s: standard error:\n%s\nwant one line that begins %q", place, stderr, want)
		}
	}
	for place, env := range withProducerAsWorker(t, "false", "logLevel: verbose\n") {
		stdout, stderr, status := run(t, env, "--validate")
		lines := strings.Split(stderr, "\n")
		if status != 1 || stdout != "" || len(lines) != 3 || !strings.HasPrefix(lines[0], "[WARN] "+place) || !strings.HasPrefix(lines[1], "[ERROR] logLevel ") {
			t.Errorf("%s and an error: exit status %d, output %q, standard error:\n%s\nwant 1, the warning and the error", place, status, stdout, stderr)
		}
	}
}

// A rate limit without one of its numbers limits nothing. That is no error, and
// the check says so.
func TestValidateNamesARateLimitThatLimitsNothing(t *testing.T) {
	cfg := testConfig(t)
	cfg.RateLimit.Worker.RequestsPerMinute = 600
	_, stderr, status := commandLine(t.Context(), []string{"--validate"}, WithConfig(cfg))
	if want := "[WARN] rateLimit.worker limits nothing: it needs requestsPerMinute and burstSize, both above 0\n"; status != 0 || stderr != want {
		t.Errorf("exit status %d, standard error:\n%s\nwant 0 and %s", status, stderr, want)
	}
	cfg.RateLimit.Worker.BurstSize = 60
	if _, stderr, status := commandLine(t.Context(), []string{"--validate"}, WithConfig(cfg)); status != 0 || stderr != "" {
		t.Errorf("with both numbers: exit status %d, standard error:\n%s\nwant 0 and nothing", status, stderr)
	}
}

// With the setting on the server would do less than the configuration says, so
// neither the check nor the start goes on.
func TestAllowProducerAsWorkerStopsTheStartWhenItIsOn(t *testing.T) {
	for place, env := range withProducerAsWorker(t, "true", "") {
		refusal := "[ERROR] " + place + " was removed in v0.7.0: "
		for want, args := range map[string][]string{refusal: {"--validate"}, "[ERROR] invalid configuration:\n" + refusal: nil} {
			stdout, stderr, status := run(t, env, args...)
			if status != 1 || stdout != "" || !strings.HasPrefix(stderr, want) || !strings.Contains(stderr, "worker scopes") || strings.Contains(stderr, "[WARN]") {
				t.Errorf("%s, %q: exit status %d, output %q, standard error:\n%s\nwant 1 and %q", place, args, status, stdout, stderr, want)
			}
		}
	}
}

// The settings of the worker subscriptions are gone, and their defaults are
// refused like any other value. Whoever checks the configuration before an upgrade
// reads of every one that is to go.
func TestTheSettingsOfWorkerSubscriptionsStopTheStart(t *testing.T) {
	const minimum, cleanup = "subscriptionMinIntervalSeconds", "SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS"
	env := map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, identity+minimum+": 5\n"), cleanup: "60"}
	for first, args := range map[string][]string{"[ERROR] ": {"--validate"}, "[ERROR] invalid configuration:\n[ERROR] ": nil} {
		stdout, stderr, status := run(t, env, args...)
		want := first + `configuration key "` + minimum + `" was removed in v0.9.0: `
		if status != 1 || stdout != "" || !strings.HasPrefix(stderr, want) || strings.Contains(stderr, "[WARN]") ||
			!strings.Contains(stderr, "\n[ERROR] environment variable \""+cleanup+`" was removed in v0.9.0: `) {
			t.Errorf("%q: exit status %d, output %q, standard error:\n%s\nwant 1 and an error about the key and the variable", args, status, stdout, stderr)
		}
	}
}

// Raft in plaintext on an address that other machines reach stops the start, and
// the check says so to whoever runs it before an upgrade: v0.8.0 logged
// codeq_raft_plaintext and went on. The ways out are to say that it is meant, an
// address on loopback, and certificates.
func TestPlaintextRaftOffLoopbackStopsTheStart(t *testing.T) {
	data := filepath.Join(t.TempDir(), "pebble")
	env := func(more map[string]string) map[string]string {
		all := map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, identity+"persistenceConfig:\n  path: "+data+"\n"+
			"raft: {enabled: true, selfId: node-1, bindAddr: \"10.0.0.7:7000\"}\n")}
		maps.Copy(all, more)
		return all
	}
	const refusal = `[ERROR] raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr "10.0.0.7:7000", which is off loopback: `
	for first, args := range map[string][]string{refusal: {"--validate"}, "[ERROR] invalid configuration:\n" + refusal: nil} {
		stdout, stderr, status := run(t, env(nil), args...)
		if status != 1 || stdout != "" || !strings.HasPrefix(stderr, first) || strings.Count(stderr, "\n") != strings.Count(first, "\n")+1 {
			t.Errorf("%q: exit status %d, output %q, standard error:\n%s\nwant 1 and nothing but %q", args, status, stdout, stderr, first)
		}
		for _, way := range []string{"Give the nodes certificates (tls.raft, see docs/security/transport.md)", "or set raft.allowInsecure: true where something else protects the port"} {
			if !strings.Contains(stderr, way) {
				t.Errorf("%q: the error does not say %q:\n%s", args, way, stderr)
			}
		}
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Errorf("the data directory was opened before the configuration was refused (stat: %v)", err)
	}

	ca := pki.NewCA(t, "nodes")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "node"), ca)
	for name, more := range map[string]map[string]string{
		"it is meant": {"RAFT_ALLOW_INSECURE": "true"},
		"loopback":    {"RAFT_BIND_ADDR": "127.0.0.1:7000"},
		"no Raft":     {"RAFT_ENABLED": "false"},
		"strict":      {"TLS_RAFT_MODE": "strict", "TLS_RAFT_CERT_FILE": files.Cert, "TLS_RAFT_KEY_FILE": files.Key, "TLS_RAFT_CLIENT_CA_FILE": files.CA},
		"permissive":  {"TLS_RAFT_MODE": "permissive", "TLS_RAFT_CERT_FILE": files.Cert, "TLS_RAFT_KEY_FILE": files.Key, "TLS_RAFT_CLIENT_CA_FILE": files.CA},
	} {
		if _, stderr, status := run(t, env(more), "--validate"); status != 0 || stderr != "" {
			t.Errorf("%s: exit status %d, standard error:\n%s\nwant 0 and nothing", name, status, stderr)
		}
	}
}

// A file that is not there is one mistake; the ones of the environment are
// reported with it, and nothing is made up about settings nobody could read.
func TestValidateReportsAMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "codeq.yml")
	stdout, stderr, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": missing, "PORT": "http", "CODEQ_ENV": "prod"}, "--validate")
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if status != 1 || stdout != "" || len(lines) != 2 || !strings.Contains(lines[0], missing) || !strings.Contains(lines[1], "PORT") {
		t.Errorf("exit status %d, output %q, errors:\n%s\nwant the file and the variable", status, stdout, stderr)
	}
}

func TestAnInvalidConfigurationStopsTheStart(t *testing.T) {
	data := filepath.Join(t.TempDir(), "pebble")
	file := writeFile(t, "prot: 8080\nlogLevel: verbose\npersistenceConfig:\n  path: "+data+"\n")
	_, stderr, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": file})
	want := []string{"[ERROR] invalid configuration:", "[ERROR] " + file + `: line 1: unknown key "prot"`, "[ERROR] logLevel"}
	lines := strings.Split(stderr, "\n")
	for i, part := range want {
		if status != 1 || len(lines) <= i || !strings.HasPrefix(lines[i], part) {
			t.Fatalf("exit status %d, errors:\n%s\nwant 1 and the lines %q", status, stderr, want)
		}
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Errorf("the data directory was opened before the configuration was refused (stat: %v)", err)
	}
}

// commandLine runs a command line in this process and returns what it wrote
// and its exit status.
func commandLine(ctx context.Context, args []string, opts ...Option) (stdout, stderr string, status int) {
	var out, errs bytes.Buffer
	status = command(ctx, append([]string{"/app/codeq-server"}, args...), &out, &errs, opts...)
	return out.String(), errs.String(), status
}

func TestTheCommandLine(t *testing.T) {
	for name, c := range map[string]struct {
		args   []string
		status int
		stderr string
	}{
		"help":            {[]string{"--help"}, 0, "Usage: codeq-server [--validate]"},
		"an unknown flag": {[]string{"--verify"}, 2, "flag provided but not defined: -verify"},
		"an argument":     {[]string{"serve"}, 2, "unexpected argument: serve"},
		"one after it":    {[]string{"--validate", "codeq.yml"}, 2, "unexpected argument: codeq.yml"},

		"help for a restore":             {[]string{restoreName, "--help"}, 0, "Usage: codeq-server restore --from <file>"},
		"a restore of nothing":           {[]string{restoreName, "--data-dir", "data"}, 2, "restore needs --from and --data-dir"},
		"a restore to nowhere":           {[]string{restoreName, "--from", "codeq.tar"}, 2, "restore needs --from and --data-dir"},
		"a restore with something else":  {[]string{restoreName, "--from", "codeq.tar", "--data-dir", "data", "now"}, 2, "unexpected argument: now"},
		"a restore with an unknown flag": {[]string{restoreName, "--force"}, 2, "flag provided but not defined: -force"},
	} {
		stdout, stderr, status := commandLine(t.Context(), c.args)
		if status != c.status || stdout != "" || !strings.Contains(stderr, c.stderr) || !strings.Contains(stderr, "Usage: ") {
			t.Errorf("%s: exit status %d, output %q, errors:\n%s\nwant %d and %q", name, status, stdout, stderr, c.status, c.stderr)
		}
	}
}

func TestTheCommandLineServesOrValidates(t *testing.T) {
	cfg := testConfig(t)
	stdout, stderr, status := commandLine(t.Context(), []string{"--validate"}, WithConfig(cfg))
	if status != 0 || stderr != "" || settings(t, stdout)["defaultLeaseSeconds"] != 60 {
		t.Errorf("--validate: exit status %d, errors %q, output:\n%s", status, stderr, stdout)
	}

	// Without the flag it is Run, which stops when the context ends.
	ctx, cancel := context.WithCancel(t.Context())
	stdout, stderr, status = commandLine(ctx, nil, WithConfig(cfg), withListening(func(net.Listener) { cancel() }))
	if status != 0 || stdout != "" || stderr != "" {
		t.Errorf("serving: exit status %d, output %q, errors %q; want 0 and nothing", status, stdout, stderr)
	}

	cfg.LogLevel, cfg.WorkerAudience = "verbose", ""
	for _, args := range [][]string{nil, {"--validate"}} {
		stdout, stderr, status = commandLine(t.Context(), args, WithConfig(cfg))
		want := "[ERROR] logLevel \"verbose\" is not debug, info, warn or error\n[ERROR] workerAudience is required\n"
		if args == nil {
			want = "[ERROR] invalid configuration:\n" + want
		}
		if status != 1 || stdout != "" || stderr != want {
			t.Errorf("%q with an invalid configuration: exit status %d, output %q, errors:\n%s\nwant 1 and\n%s", args, status, stdout, stderr, want)
		}
	}
}

// failingWriter refuses what is written to it.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestValidateWithOptions(t *testing.T) {
	cfg := testConfig(t)
	var out bytes.Buffer
	if err := Validate(&out, WithConfig(cfg)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := settings(t, out.String()); got["defaultLeaseSeconds"] != 60 || got["producerAuthConfig"] != "***" {
		t.Errorf("the output is not the given configuration:\n%s", out.String())
	}
	refused := errors.New("disk full")
	if err := Validate(failingWriter{refused}, WithConfig(cfg)); !errors.Is(err, refused) {
		t.Errorf("Validate = %v, want the error of the writer", err)
	}

	// An installed validator takes the place of the provider, which is not
	// built, by Validate as little as by Run.
	cfg.ProducerAuthProvider = "nope"
	if err := Validate(io.Discard, WithConfig(cfg)); err == nil {
		t.Error("an unknown provider was accepted")
	}
	if err := Validate(io.Discard, WithConfig(cfg), WithProducerValidator(&tokenValidator{})); err != nil {
		t.Errorf("Validate with a validator of its own: %v", err)
	}

	out.Reset()
	cfg.WorkerAudience = ""
	var invalid *config.ValueError
	if err := Validate(&out, WithConfig(cfg)); !errors.As(err, &invalid) || invalid.Key != "workerAudience" || out.Len() != 0 {
		t.Errorf("Validate = %v with output %q, want the error alone", err, out.String())
	}
}
