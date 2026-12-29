package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestLoadConfigOptional_EmptyPath tests loading when file path is empty
func TestLoadConfigOptional_EmptyPath(t *testing.T) {
	// Set environment variable to verify env override works with empty path
	t.Setenv("PORT", "9999")

	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional with empty path should not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil config")
	}
	// Verify environment variable was applied
	if cfg.Port != 9999 {
		t.Errorf("Expected Port=9999 from env, got %d", cfg.Port)
	}
}

// TestLoadConfigOptional_WhitespacePath tests loading when file path is only whitespace
func TestLoadConfigOptional_WhitespacePath(t *testing.T) {
	cfg, err := LoadConfigOptional("   ")
	if err != nil {
		t.Fatalf("LoadConfigOptional with whitespace path should not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil config")
	}
}

// A path that names no readable file is a mistake, not a configuration
// without a file: the server would run with settings nobody chose.
func TestLoadConfigOptional_FileNotExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "config-does-not-exist.yaml")
	cfg, err := LoadConfigOptional(missing)
	if cfg != nil || !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing file: %v, %v; want an error that names it", cfg, err)
	}

	directory := t.TempDir()
	cfg, err = LoadConfigOptional(directory)
	if cfg != nil || err == nil || !strings.Contains(err.Error(), directory) {
		t.Fatalf("a directory: %v, %v; want an error that names it", cfg, err)
	}
}

// TestLoadConfigOptional_InvalidYAML tests loading when file exists but has invalid YAML
func TestLoadConfigOptional_InvalidYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "invalid.yaml")

	// Write invalid YAML
	invalidYAML := `
port: 8080
logLevel: "info"
  invalid indentation here
  more bad yaml
`
	if err := os.WriteFile(configPath, []byte(invalidYAML), 0o644); err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}

	_, err := LoadConfigOptional(configPath)
	if err == nil {
		t.Fatal("Expected error when loading invalid YAML, got nil")
	}
}

// TestLoadConfigOptional_ValidConfig tests loading when file exists with valid config
func TestLoadConfigOptional_ValidConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "valid.yaml")

	// Write valid YAML
	validYAML := `
port: 8080
identityServiceUrl: "http://identity:8080"
logLevel: "info"
env: "prod"
`
	if err := os.WriteFile(configPath, []byte(validYAML), 0o644); err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}

	cfg, err := LoadConfigOptional(configPath)
	if err != nil {
		t.Fatalf("LoadConfigOptional with valid config should not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil config")
	}

	// Verify values from file were loaded
	if cfg.Port != 8080 {
		t.Errorf("Expected Port=8080, got %d", cfg.Port)
	}
	if cfg.IdentityServiceURL != "http://identity:8080" {
		t.Errorf("Expected IdentityServiceURL='http://identity:8080', got %q", cfg.IdentityServiceURL)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("Expected LogLevel='info', got %q", cfg.LogLevel)
	}
	if cfg.Env != "prod" {
		t.Errorf("Expected Env='prod', got %q", cfg.Env)
	}
}

// TestLoadConfigOptional_EnvOverrides tests that environment variables override file values
func TestLoadConfigOptional_EnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	// Write config file
	configYAML := `
port: 8080
identityServiceUrl: "http://file-identity:8080"
logLevel: "info"
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0o644); err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}

	// Set environment variables that should override file values
	t.Setenv("PORT", "9090")
	t.Setenv("IDENTITY_SERVICE_URL", "http://env-identity:9090")

	cfg, err := LoadConfigOptional(configPath)
	if err != nil {
		t.Fatalf("LoadConfigOptional should not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil config")
	}

	// Verify environment variables override file values
	if cfg.Port != 9090 {
		t.Errorf("Expected Port=9090 from env, got %d", cfg.Port)
	}
	if cfg.PersistenceProvider != providerPebble {
		t.Errorf("Expected PersistenceProvider=pebble, got %q", cfg.PersistenceProvider)
	}
	if cfg.IdentityServiceURL != "http://env-identity:9090" {
		t.Errorf("Expected IdentityServiceURL='http://env-identity:9090' from env, got %q", cfg.IdentityServiceURL)
	}
}

// TestLoadConfigOptional_EnvOverridesEmptyFile tests env overrides work when file path is empty
func TestLoadConfigOptional_EnvOverridesEmptyFile(t *testing.T) {
	// Set multiple environment variables
	t.Setenv("PORT", "7070")
	t.Setenv("IDENTITY_SERVICE_API_KEY", "test-api-key")
	t.Setenv("PRODUCER_AUTH_PROVIDER", "static")

	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional with empty path should not error: %v", err)
	}

	// Verify environment variables were applied
	if cfg.Port != 7070 {
		t.Errorf("Expected Port=7070 from env, got %d", cfg.Port)
	}
	if cfg.PersistenceProvider != providerPebble {
		t.Errorf("Expected PersistenceProvider=pebble, got %q", cfg.PersistenceProvider)
	}
	if cfg.IdentityServiceApiKey != "test-api-key" {
		t.Errorf("Expected IdentityServiceApiKey='test-api-key' from env, got %q", cfg.IdentityServiceApiKey)
	}
	if cfg.ProducerAuthProvider != "static" {
		t.Errorf("Expected ProducerAuthProvider='static' from env, got %q", cfg.ProducerAuthProvider)
	}
}

func TestValidate_RaftTopicCatalogProtocol(t *testing.T) {
	const nodeID = "node-1"
	base := func(protocol string) *Config {
		return &Config{
			Env:                 "dev",
			WorkerAudience:      "codeq-worker",
			PersistenceProvider: "pebble",
			Raft: RaftConfig{
				Enabled:              true,
				SelfID:               nodeID,
				BindAddr:             "127.0.0.1:7000",
				Peers:                map[string]string{nodeID: "127.0.0.1:7000"},
				TopicCatalogProtocol: protocol,
			},
		}
	}
	for _, protocol := range []string{"", "v1", " v1 "} {
		if err := base(protocol).Validate(); err != nil {
			t.Fatalf("protocol %q rejected: %v", protocol, err)
		}
	}
	if err := base("v2").Validate(); err == nil || !strings.Contains(err.Error(), "topicCatalogProtocol") {
		t.Fatalf("unsupported protocol error = %v", err)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("PERSISTENCE_PROVIDER", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "codeq.yml")
	if err := os.WriteFile(path, []byte("port: 9090\npersistenceProvider: pebble\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Port != 9090 || cfg.PersistenceProvider != providerPebble {
		t.Fatalf("port=%d provider=%s", cfg.Port, cfg.PersistenceProvider)
	}
	if _, err := LoadConfig(filepath.Join(dir, "missing.yml")); err == nil {
		t.Fatal("expected missing file error")
	}
	bad := filepath.Join(dir, "bad.yml")
	if err := os.WriteFile(bad, []byte(":\n  -"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("expected yaml error")
	}
}

func TestListenersHaveToBeAddresses(t *testing.T) {
	valid := Config{Env: "dev", WorkerAudience: "w", Port: 0, WorkerStreamAddr: ":9091", ProducerStreamAddr: "127.0.0.1:0"}
	if keys := invalidKeys(&valid); len(keys) != 0 {
		t.Errorf("valid listeners refused: %v", keys)
	}
	raft := RaftConfig{Enabled: true, SelfID: "a", BindAddr: "7000"}
	invalid := Config{Env: "dev", WorkerAudience: "w", Port: 70000, WorkerStreamAddr: "9091", ProducerStreamAddr: "localhost", Raft: raft}
	if keys, want := invalidKeys(&invalid), []string{"port", "workerStreamAddr", "producerStreamAddr", "raft.bindAddr"}; !slices.Equal(keys, want) {
		t.Errorf("refused %v, want %v", keys, want)
	}
	// The form alone does not make an address: the port has to exist, by
	// number or by name.
	for addr, want := range map[string]bool{
		"127.0.0.1:65535": true, "localhost:https": true, "127.0.0.1:": true, "[::1]:0": true,
		":65536": false, ":-1": false, "127.0.0.1:nosuchport": false, "[::1:0": false,
	} {
		c := Config{Env: "dev", WorkerAudience: "w", ProducerStreamAddr: addr}
		if accepted := len(invalidKeys(&c)) == 0; accepted != want {
			t.Errorf("producerStreamAddr %q: accepted = %v, want %v", addr, accepted, want)
		}
	}
	// Spaces around the address of a stream do no harm. Raft keeps them.
	raft.BindAddr = " 127.0.0.1:7000"
	spaces := Config{Env: "dev", WorkerAudience: "w", WorkerStreamAddr: " :9091 ", Raft: raft}
	if keys := invalidKeys(&spaces); !slices.Equal(keys, []string{"raft.bindAddr"}) {
		t.Errorf("refused %v, want raft.bindAddr", keys)
	}
	// Without Raft nothing listens there.
	raft.Enabled = false
	off := Config{Env: "dev", WorkerAudience: "w", Raft: raft}
	if keys := invalidKeys(&off); len(keys) != 0 {
		t.Errorf("a Raft address without Raft refused: %v", keys)
	}
}

// A client dials the advertised address as it is, so it has to be one that leads
// somewhere, and there has to be a stream behind it.
func TestAdvertisedAddressesHaveToLeadSomewhere(t *testing.T) {
	for addr, want := range map[string]bool{
		"workers.example.com:443": true, "10.0.0.7:9091": true, "[2001:db8::1]:9091": true, " node-1:9091 ": true, "": true, "  ": true,
		":9091": false, "node-1": false, "node-1:0": false, "node-1:": false, "node-1:https": false, "node-1:65536": false, "node-1:-1": false,
		"0.0.0.0:9091": false, "[::]:9091": false, "http://node-1:9091": false, " node-1 :9091": false,
	} {
		both := Config{
			Env: "dev", WorkerAudience: "w", WorkerStreamAddr: ":9091", ProducerStreamAddr: ":9092",
			WorkerStreamAdvertiseAddr: addr, ProducerStreamAdvertiseAddr: addr,
		}
		refused := []string{"workerStreamAdvertiseAddr", "producerStreamAdvertiseAddr"}
		if want {
			refused = nil
		}
		if keys := invalidKeys(&both); !slices.Equal(keys, refused) {
			t.Errorf("%q: refused %v, want %v", addr, keys, refused)
		}
	}
	// The one of the workers does not stand in for the one of the producers.
	alone := Config{
		Env: "dev", WorkerAudience: "w", WorkerStreamAddr: ":9091",
		WorkerStreamAdvertiseAddr: "node-1:9091", ProducerStreamAdvertiseAddr: "node-1:9092",
	}
	var invalid *ValueError
	if err := alone.Validate(); !errors.As(err, &invalid) || invalid.Key != "producerStreamAdvertiseAddr" || !strings.Contains(invalid.Problem, "needs producerStreamAddr") {
		t.Errorf("an address without a stream behind it: %v", err)
	}
}

// Check goes on where the loaders stop: the errors of the values come with the
// ones of the file and the environment, and so does what could be read.
func TestCheckReportsTheLoadAndTheValuesTogether(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("PORT", "http")
	cfg, err := Check(writeConfig(t, "prot: 1\nport: 70000\ndefaultLeaseSeconds: 77\n"))
	if cfg == nil || cfg.DefaultLeaseSeconds != 77 {
		t.Errorf("configuration = %+v, want what could be read", cfg)
	}
	if len(errorsOf[*UnknownKeyError](err)) != 1 || len(errorsOf[*EnvError](err)) != 1 || !slices.Equal(invalidKeys(cfg), []string{"port"}) {
		t.Errorf("error = %v, want the key, the variable and the value", err)
	}
	if lines := strings.Split(fmt.Sprint(err), "\n"); len(lines) != 3 {
		t.Errorf("error = %v, want one line each", err)
	}

	// Without the file there is nothing to validate, and the environment is
	// checked all the same.
	cfg, err = Check(filepath.Join(t.TempDir(), "missing.yml"))
	if cfg != nil || !errors.Is(err, fs.ErrNotExist) || len(errorsOf[*EnvError](err)) != 1 || len(errorsOf[*ValueError](err)) != 0 {
		t.Errorf("missing file: %+v, %v; want the file and the variable", cfg, err)
	}

	t.Setenv("PORT", "9090")
	if cfg, err := Check(""); err != nil || cfg.Port != 9090 {
		t.Errorf("no file: %+v, %v", cfg, err)
	}
}

func TestValidate_RaftSettings(t *testing.T) {
	// Its port has no TLS, which is another matter (TestPlaintextRaftOffLoopbackStopsTheStart).
	valid := RaftConfig{Enabled: true, SelfID: "a", BindAddr: "10.0.0.1:7000", AllowInsecure: true, Peers: map[string]string{"a": "10.0.0.1:7000"}}
	zero, below := 0, -1
	for name, c := range map[string]struct {
		change func(*RaftConfig)
		want   []string
	}{
		"valid":               {func(*RaftConfig) {}, nil},
		"off":                 {func(r *RaftConfig) { *r = RaftConfig{TopicCatalogProtocol: "v9"} }, nil},
		"nothing but on":      {func(r *RaftConfig) { *r = RaftConfig{Enabled: true} }, []string{"raft.selfId", "raft.bindAddr"}},
		"not among the peers": {func(r *RaftConfig) { r.SelfID = "b" }, []string{"raft.selfId"}},
		"unknown protocols":   {func(r *RaftConfig) { r.TopicCatalogProtocol, r.ScheduleCatalogProtocol = "v2", "v3" }, []string{"raft.topicCatalogProtocol", "raft.scheduleCatalogProtocol"}},
		"pinned at zero":      {func(r *RaftConfig) { r.MaxClusterVersion = &zero }, nil},
		"pinned below zero":   {func(r *RaftConfig) { r.MaxClusterVersion = &below }, []string{"raft.maxClusterVersion"}},
		// The pin holds back a node without Raft too.
		"off, pinned below zero": {func(r *RaftConfig) { *r = RaftConfig{MaxClusterVersion: &below} }, []string{"raft.maxClusterVersion"}},
	} {
		cfg := &Config{Env: "dev", WorkerAudience: "w", Raft: valid}
		c.change(&cfg.Raft)
		if keys := invalidKeys(cfg); !slices.Equal(keys, c.want) {
			t.Errorf("%s: refused %v, want %v", name, keys, c.want)
		}
	}
}

// Any other name used to select a default without a word: the times of the
// tasks were UTC, and the retries followed exp_full_jitter.
func TestValidate_NamesTheServerDoesNotKnow(t *testing.T) {
	for key, c := range map[string]struct {
		set     func(*Config, string)
		valid   []string
		invalid []string
	}{
		"timezone": {
			func(c *Config, v string) { c.Timezone = v },
			[]string{"", "UTC", "America/Sao_Paulo", "Europe/Lisbon", "Etc/GMT+3"},
			[]string{"America/Sao_Paolo", "GMT-3h", "Brasilia", " UTC", "../etc/passwd"},
		},
		"backoffPolicy": {
			func(c *Config, v string) { c.BackoffPolicy = v },
			[]string{"", "exp_full_jitter", "exp_equal_jitter", "exponential", "linear", "fixed"},
			[]string{"exponential_jitter", "Fixed", "none", " fixed"},
		},
	} {
		for _, value := range append(c.valid, c.invalid...) {
			cfg := &Config{Env: "dev", WorkerAudience: "w"}
			c.set(cfg, value)
			want := []string{key}
			if slices.Contains(c.valid, value) {
				want = nil
			}
			if keys := invalidKeys(cfg); !slices.Equal(keys, want) {
				t.Errorf("%s %q: refused %v, want %v", key, value, keys, want)
			}
		}
	}
}

// TestMaxDeferralsDefault: 1000 unless the file or the environment says
// otherwise. There is no unbounded setting, so a value that is not positive
// means the default as well.
func TestMaxDeferralsDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, tc := range []struct {
		name, file, env string
		want            int
	}{
		{"nothing set", "port: 8080", "", 1000},
		{"the file", "maxDeferralsDefault: 25", "", 25},
		{"the environment wins", "maxDeferralsDefault: 25", "40", 40},
		{"zero", "maxDeferralsDefault: 0", "", 1000},
		{"negative", "", "-1", 1000},
	} {
		if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MAX_DEFERRALS_DEFAULT", tc.env)
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if cfg.MaxDeferralsDefault != tc.want {
			t.Errorf("%s: maxDeferralsDefault = %d, want %d", tc.name, cfg.MaxDeferralsDefault, tc.want)
		}
	}
}
