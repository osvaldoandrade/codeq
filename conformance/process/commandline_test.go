package process

import (
	"encoding/json"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// The server it describes could not start here: its ports are taken and its
// data directory lies below a file. Checking the configuration does not
// notice, because it opens nothing.
func TestValidatePrintsTheEffectiveConfiguration(t *testing.T) {
	t.Parallel()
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
		"CODEQ_CONFIG_PATH":  file,
		"PORT":               strings.TrimPrefix(taken.Addr().String(), "127.0.0.1:"),
		"PERSISTENCE_CONFIG": string(persistence),
		"WORKER_AUTH_CONFIG": `"variable-SECRET"`,
		"CODEQ_ENV":          "prod",
	}, "--validate")
	if status != 0 || stderr != "" {
		t.Fatalf("exit status %d, standard error %q; want 0 and nothing", status, stderr)
	}
	if strings.Contains(stdout+stderr, "SECRET") {
		t.Errorf("the output holds a secret:\n%s%s", stdout, stderr)
	}
	got := settings(t, stdout)
	for key, want := range map[string]any{
		"port":                taken.Addr().(*net.TCPAddr).Port, // the variable over the file
		"env":                 "prod",                           // the variable
		"defaultLeaseSeconds": 77,                               // the file
		"requeueInspectLimit": 200,                              // the default
		"webhookHmacSecret":   "***",
		"producerAuthConfig":  "***",
		"workerAuthConfig":    "***",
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
	t.Parallel()
	file := writeFile(t, `
prot: 8080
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
		"line 6: not valid JSON",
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
	t.Parallel()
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

// A rate limit without one of its numbers limits nothing. That is no error, and
// the check says so.
func TestValidateNamesARateLimitThatLimitsNothing(t *testing.T) {
	t.Parallel()
	cfg := basic(t)
	cfg.RateLimit.Worker.RequestsPerMinute = 600
	_, stderr, status := validate(t, cfg)
	if want := "[WARN] rateLimit.worker limits nothing: it needs requestsPerMinute and burstSize, both above 0\n"; status != 0 || stderr != want {
		t.Errorf("exit status %d, standard error:\n%s\nwant 0 and %s", status, stderr, want)
	}
	cfg.RateLimit.Worker.BurstSize = 60
	if _, stderr, status := validate(t, cfg); status != 0 || stderr != "" {
		t.Errorf("with both numbers: exit status %d, standard error:\n%s\nwant 0 and nothing", status, stderr)
	}
}

// Raft in plaintext on an address that other machines reach stops the start, and
// the check says so. The ways out are to say that it is meant, an address on
// loopback, and certificates.
func TestPlaintextRaftOffLoopbackStopsTheStart(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "codeq.yml")
	stdout, stderr, status := run(t, map[string]string{"CODEQ_CONFIG_PATH": missing, "PORT": "http", "CODEQ_ENV": "prod"}, "--validate")
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if status != 1 || stdout != "" || len(lines) != 2 || !strings.Contains(lines[0], missing) || !strings.Contains(lines[1], "PORT") {
		t.Errorf("exit status %d, output %q, errors:\n%s\nwant the file and the variable", status, stdout, stderr)
	}
}

func TestAnInvalidConfigurationStopsTheStart(t *testing.T) {
	t.Parallel()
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

func TestTheCommandLine(t *testing.T) {
	t.Parallel()
	program := filepath.Base(node.Binary(t))
	for name, c := range map[string]struct {
		args   []string
		status int
		stderr string
	}{
		"help":            {[]string{"--help"}, 0, "Usage: " + program + " [--validate]"},
		"an unknown flag": {[]string{"--verify"}, 2, "flag provided but not defined: -verify"},
		"an argument":     {[]string{"serve"}, 2, "unexpected argument: serve"},
		"one after it":    {[]string{"--validate", "codeq.yml"}, 2, "unexpected argument: codeq.yml"},

		"help for a restore":             {[]string{"restore", "--help"}, 0, "Usage: " + program + " restore --from <file>"},
		"a restore of nothing":           {[]string{"restore", "--data-dir", "data"}, 2, "restore needs --from and --data-dir"},
		"a restore to nowhere":           {[]string{"restore", "--from", "codeq.tar"}, 2, "restore needs --from and --data-dir"},
		"a restore with something else":  {[]string{"restore", "--from", "codeq.tar", "--data-dir", "data", "now"}, 2, "unexpected argument: now"},
		"a restore with an unknown flag": {[]string{"restore", "--force"}, 2, "flag provided but not defined: -force"},
	} {
		stdout, stderr, status := run(t, nil, c.args...)
		if status != c.status || stdout != "" || !strings.Contains(stderr, c.stderr) || !strings.Contains(stderr, "Usage: ") {
			t.Errorf("%s: exit status %d, output %q, errors:\n%s\nwant %d and %q", name, status, stdout, stderr, c.status, c.stderr)
		}
	}
}

func TestTheCommandLineServesOrValidates(t *testing.T) {
	t.Parallel()
	cfg := basic(t)
	stdout, stderr, status := validate(t, cfg)
	if status != 0 || stderr != "" || settings(t, stdout)["defaultLeaseSeconds"] != 60 {
		t.Errorf("--validate: exit status %d, errors %q, output:\n%s", status, stderr, stdout)
	}

	// Without the flag it serves, until somebody stops it. At the level error it has
	// nothing to say about that.
	r := start(t, cfg)
	r.Stop()
	if r.Output() != "" || strings.Contains(r.Errors(), "[ERROR]") {
		t.Errorf("serving: output %q, errors %q; want no lines and no errors", r.Output(), r.Errors())
	}

	cfg.LogLevel, cfg.Env = "verbose", "production"
	const want = "[ERROR] logLevel \"verbose\" is not debug, info, warn or error\n[ERROR] env \"production\" is not dev or prod\n"
	if stdout, stderr, status := validate(t, cfg); status != 1 || stdout != "" || stderr != want {
		t.Errorf("--validate with an invalid configuration: exit status %d, output %q, errors:\n%s\nwant 1 and\n%s", status, stdout, stderr, want)
	}
	if stderr := refused(t, cfg); !strings.HasSuffix(stderr, "[ERROR] invalid configuration:\n"+want) {
		t.Errorf("serving with an invalid configuration: errors:\n%s\nwant\n%s", stderr, want)
	}
}

// validate runs --validate with these settings.
func validate(t *testing.T, cfg *node.Settings) (stdout, stderr string, status int) {
	t.Helper()
	text, err := cfg.YAML()
	if err != nil {
		t.Fatal(err)
	}
	return run(t, map[string]string{"CODEQ_CONFIG_PATH": writeFile(t, string(text))}, "--validate")
}
