package config

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// variables returns the variables the loader reads, asking the loader.
func variables() []string {
	var names []string
	applyEnvironment(&Config{}, func(name string) string {
		names = append(names, name)
		return ""
	})
	return names
}

// from is an environment with the given variables and nothing else.
func from(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

// textVariables take any text; what it has to be is up to Validate.
var textVariables = append(
	tlsTextVariables(),
	"CODEQ_ENV", "LOG_LEVEL", "LOG_FORMAT", "PERSISTENCE_PROVIDER", "WORKER_STREAM_ADDR", "PRODUCER_STREAM_ADDR",
	"WORKER_STREAM_ADVERTISE_ADDR", "PRODUCER_STREAM_ADVERTISE_ADDR",
	"RAFT_SELF_ID", "RAFT_BIND_ADDR", "RAFT_TOPIC_CATALOG_PROTOCOL", "RAFT_SCHEDULE_CATALOG_PROTOCOL", "RAFT_PEER_HTTP_CA_FILE",
	"TRACING_SERVICE_NAME", "OTEL_SERVICE_NAME", "TRACING_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT",
	"IDENTITY_SERVICE_URL", "IDENTITY_SERVICE_API_KEY", "IDENTITY_JWKS_URL", "IDENTITY_ISSUER", "IDENTITY_AUDIENCE",
	"TOPIC_CONTROLLER_AUTHORITY_URL", "PRODUCER_AUTH_PROVIDER", "WORKER_AUTH_PROVIDER", "LOCAL_ARTIFACTS_DIR",
	"BACKOFF_POLICY", "WORKER_JWKS_URL", "WORKER_AUDIENCE", "WORKER_ISSUER", "WEBHOOK_HMAC_SECRET",
)

// listVariables take a list of any words.
var listVariables = []string{"WEBHOOKS_ALLOWED_SCHEMES", "WEBHOOKS_ALLOWED_HOSTS", "RAFT_JOIN"}

// Every variable is tried with a value that is no number, no boolean, no
// pairs and no JSON. One that takes text keeps it as it is, one that takes a
// list keeps it as its entry; every other one is reported by its name and
// leaves the configuration alone.
func TestEveryVariableIsReadOrReported(t *testing.T) {
	const value = " not a value "
	names := variables()
	if len(names) < 60 {
		t.Fatalf("the loader reads %d variables, which is too few: %v", len(names), names)
	}
	for _, name := range names {
		cfg := &Config{}
		errs := applyEnvironment(cfg, from(map[string]string{name: value}))
		if slices.Contains(textVariables, name) || slices.Contains(listVariables, name) {
			want := value
			if slices.Contains(listVariables, name) {
				want = "- " + strings.TrimSpace(value) + "\n"
			}
			if len(errs) != 0 || !strings.Contains(mustYAML(t, cfg), want) {
				t.Errorf("%s: errors %v; want its text in the configuration", name, errs)
			}
			continue
		}
		var invalid *EnvError
		if len(errs) != 1 || !errors.As(errs[0], &invalid) || invalid.Name != name {
			t.Errorf("%s: errors = %v, want one EnvError that names it", name, errs)
		}
		if !reflect.DeepEqual(cfg, &Config{}) {
			t.Errorf("%s: the configuration changed to %+v", name, cfg)
		}
	}
}

func mustYAML(t *testing.T, cfg *Config) string {
	t.Helper()
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestLoadReportsEveryMalformedVariableAtOnce(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("PORT", "http")
	t.Setenv("TRACING_ENABLED", "enabled")
	t.Setenv("MEMORY_LIMIT_BYTES", "512Mi")
	_, err := LoadConfigOptional("")
	var names []string
	for _, invalid := range errorsOf[*EnvError](err) {
		names = append(names, invalid.Name)
	}
	if want := []string{"PORT", "TRACING_ENABLED", "MEMORY_LIMIT_BYTES"}; !slices.Equal(names, want) {
		t.Errorf("reported %v, want %v (%v)", names, want, err)
	}
}

func TestBooleanVariables(t *testing.T) {
	for want, values := range map[bool][]string{
		true:  {"true", "TRUE", "True", "1", "yes", " yes "},
		false: {"false", "FALSE", "0", "no", "No"},
	} {
		for _, value := range values {
			// The file says the opposite, so the variable is what decides.
			cfg := &Config{Raft: RaftConfig{Enabled: !want}}
			if errs := applyEnvironment(cfg, from(map[string]string{"RAFT_ENABLED": value})); len(errs) != 0 || cfg.Raft.Enabled != want {
				t.Errorf("RAFT_ENABLED=%q: %v, %v; want %v", value, cfg.Raft.Enabled, errs, want)
			}
		}
	}
	// Before, all of these meant false, "on" and "enabled" included.
	for _, value := range []string{"on", "off", "enabled", "t", "f", "y", "n", "2", "truee"} {
		if errs := applyEnvironment(&Config{}, from(map[string]string{"RAFT_ENABLED": value})); len(errs) != 1 {
			t.Errorf("RAFT_ENABLED=%q was accepted", value)
		}
	}
}

func TestNumberVariables(t *testing.T) {
	cfg := &Config{}
	errs := applyEnvironment(cfg, from(map[string]string{
		"PORT": " 9090 ", "MAX_ATTEMPTS_DEFAULT": "0", "MEMORY_LIMIT_BYTES": "8589934592",
		"STORAGE_RESERVE_BYTES": "0", "TRACING_SAMPLE_RATIO": "0.25", "DEFAULT_LEASE_SECONDS": "90", "REQUEUE_INSPECT_LIMIT": "7",
	}))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if cfg.Port != 9090 || cfg.MaxAttemptsDefault != 0 || cfg.Memory.LimitBytes != 8<<30 || cfg.TracingSampleRatio != 0.25 ||
		cfg.DefaultLeaseSeconds != 90 || cfg.RequeueInspectLimit != 7 {
		t.Errorf("configuration = %+v", cfg)
	}
	// Zero disables the reserve; unset is the default.
	if cfg.Storage.ReserveBytes == nil || *cfg.Storage.ReserveBytes != 0 {
		t.Errorf("reserveBytes = %v, want 0", cfg.Storage.ReserveBytes)
	}

	for name, values := range map[string][]string{
		"PORT":                 {"80.5", "0x1F90", "8_080", "99999999999999999999"},
		"MEMORY_LIMIT_BYTES":   {"1e9", "512Mi", "9223372036854775808"},
		"TRACING_SAMPLE_RATIO": {"half", "NaN", "Inf", "-inf", "0,5"},
	} {
		for _, value := range values {
			if errs := applyEnvironment(&Config{}, from(map[string]string{name: value})); len(errs) != 1 {
				t.Errorf("%s=%q was accepted", name, value)
			}
		}
	}
}

// The Raft timings have never taken zero from a variable: it stands for the
// default, and a compose file that passes ${RAFT_ELECTION_MS:-0} on keeps
// the value of the file. A negative one was ignored too and is an error now.
func TestZeroLeavesARaftTimingAlone(t *testing.T) {
	timings := map[string]func(*RaftConfig) *int{
		"RAFT_HEARTBEAT_MS":          func(r *RaftConfig) *int { return &r.HeartbeatMS },
		"RAFT_ELECTION_MS":           func(r *RaftConfig) *int { return &r.ElectionMS },
		"RAFT_LEADER_LEASE_MS":       func(r *RaftConfig) *int { return &r.LeaderLeaseMS },
		"RAFT_COMMIT_MS":             func(r *RaftConfig) *int { return &r.CommitMS },
		"RAFT_APPLY_TIMEOUT_SECONDS": func(r *RaftConfig) *int { return &r.ApplyTimeoutSeconds },
	}
	for name, timing := range timings {
		cfg := &Config{}
		*timing(&cfg.Raft) = 70
		if errs := applyEnvironment(cfg, from(map[string]string{name: "0"})); len(errs) != 0 || *timing(&cfg.Raft) != 70 {
			t.Errorf("%s=0: %d, %v; want the 70 of the file", name, *timing(&cfg.Raft), errs)
		}
		if errs := applyEnvironment(cfg, from(map[string]string{name: "-5"})); len(errs) != 1 || *timing(&cfg.Raft) != 70 {
			t.Errorf("%s=-5: %d, %v; want an error", name, *timing(&cfg.Raft), errs)
		}
		if errs := applyEnvironment(cfg, from(map[string]string{name: "30"})); len(errs) != 0 || *timing(&cfg.Raft) != 30 {
			t.Errorf("%s=30: %d, %v", name, *timing(&cfg.Raft), errs)
		}
	}
}

// The OTEL_ variables belong to every program in a container. They count
// only when the one of codeQ is not set, and neither does a mistake in them.
func TestTheVariableOfCodeQWinsOverTheGenericOne(t *testing.T) {
	cfg := &Config{TracingOtlpInsecure: true}
	errs := applyEnvironment(cfg, from(map[string]string{
		"TRACING_SERVICE_NAME": "mine", "OTEL_SERVICE_NAME": "generic",
		"TRACING_OTLP_INSECURE": "false", "OTEL_EXPORTER_OTLP_INSECURE": "whatever",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "collector:4317",
	}))
	if len(errs) != 0 || cfg.TracingServiceName != "mine" || cfg.TracingOtlpInsecure || cfg.TracingOtlpEndpoint != "collector:4317" {
		t.Errorf("tracing = %q, insecure %v, %q; errors %v", cfg.TracingServiceName, cfg.TracingOtlpInsecure, cfg.TracingOtlpEndpoint, errs)
	}
}

func TestAnErrorAboutAVariableRepeatsNoSecret(t *testing.T) {
	const secret = "hunter2"
	for name, value := range map[string]string{
		"PRODUCER_AUTH_CONFIG": `{"token":"` + secret + `"`,
		"WORKER_AUTH_CONFIG":   secret,
		"PERSISTENCE_CONFIG":   secret,
		"RAFT_PEER_HTTP_ADDRS": "http://user:" + secret + "@node-1:8080",
	} {
		errs := applyEnvironment(&Config{}, from(map[string]string{name: value}))
		if len(errs) != 1 || strings.Contains(errs[0].Error(), secret) {
			t.Errorf("%s: errors = %v, want one without the value", name, errs)
		}
	}
}

// A setting in a shipped compose file that the server does not read looks
// configured and is not. PERSISTENCE_CONFIG tells which services are codeQ.
func TestTheServerReadsEveryVariableTheComposeFilesSet(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "deploy", "docker-compose", "*", "compose.yaml"))
	if err != nil || len(files) < 3 {
		t.Fatalf("compose files = %v, %v; want at least the three shipped ones", files, err)
	}
	read := append(variables(), "GIN_MODE") // gin reads this one itself
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var compose struct {
			Services map[string]struct {
				Environment yaml.Node `yaml:"environment"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(data, &compose); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		servers := 0
		for service, s := range compose.Services {
			set := environmentNames(t, &s.Environment)
			if !slices.Contains(set, "PERSISTENCE_CONFIG") {
				continue
			}
			servers++
			for _, name := range set {
				if !slices.Contains(read, name) {
					t.Errorf("%s: service %s sets %s, which the server does not read", path, service, name)
				}
			}
		}
		if servers == 0 {
			t.Errorf("%s: found no codeQ server", path)
		}
	}
}

// environmentNames returns the variables of a compose service, which writes
// them as a mapping or as a list of NAME=value.
func environmentNames(t *testing.T, node *yaml.Node) []string {
	t.Helper()
	switch node.Kind {
	case yaml.MappingNode:
		var set map[string]string
		if err := node.Decode(&set); err != nil {
			t.Fatal(err)
		}
		return slices.Sorted(maps.Keys(set))
	case yaml.SequenceNode:
		var set []string
		if err := node.Decode(&set); err != nil {
			t.Fatal(err)
		}
		for i := range set {
			set[i], _, _ = strings.Cut(set[i], "=")
		}
		return set
	default:
		return nil
	}
}
