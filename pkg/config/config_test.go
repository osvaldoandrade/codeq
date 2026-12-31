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
	if cfg.ProducerAuthProvider != "static" {
		t.Errorf("Expected ProducerAuthProvider='static' from env, got %q", cfg.ProducerAuthProvider)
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

// The HTTP listener has its address in bindAddr, next to its port. Nobody has to
// set it: without it the server listens on every interface.
func TestTheHTTPListenerTakesItsAddressFromTheFileAndTheEnvironment(t *testing.T) {
	t.Setenv("BIND_ADDR", "")
	if cfg, err := LoadConfigOptional(""); err != nil || cfg.BindAddr != "" {
		t.Fatalf("nothing set: bindAddr = %q, %v; want none", cfg.BindAddr, err)
	}
	path := writeConfig(t, "port: 8181\nbindAddr: 127.0.0.1\n")
	for name, load := range loaders {
		if cfg, err := load(path); err != nil || cfg.BindAddr != "127.0.0.1" || cfg.Port != 8181 {
			t.Errorf("%s: bindAddr = %q, port %d, %v; want what the file says", name, cfg.BindAddr, cfg.Port, err)
		}
	}
	// YAML reads an IPv6 address that ends in a colon as something else, so the
	// documents put them all in quotes.
	for written, want := range map[string]string{`"::1"`: "::1", `"::"`: "::", `"2001:db8::"`: "2001:db8::", "::1": "::1", "localhost": "localhost"} {
		if cfg, err := Check(writeConfig(t, "bindAddr: "+written+"\n")); err != nil || cfg.BindAddr != want {
			t.Errorf("bindAddr: %s in the file: %v; want %q accepted", written, err, want)
		}
	}
	t.Setenv("BIND_ADDR", "::1")
	cfg, err := Check(path)
	if err != nil || cfg.BindAddr != "::1" {
		t.Errorf("bindAddr = %q, %v; want the variable over the file", cfg.BindAddr, err)
	}
	// Check refuses what the file and the variable say alike.
	for _, source := range []struct{ file, variable string }{{"bindAddr: 127.0.0.1:8181\n", ""}, {"bindAddr: 127.0.0.1\n", "127.0.0.1:8181"}} {
		t.Setenv("BIND_ADDR", source.variable)
		cfg, err := Check(writeConfig(t, source.file))
		if invalid := errorsOf[*ValueError](err); len(invalid) != 1 || invalid[0].Key != "bindAddr" || cfg == nil {
			t.Errorf("file %q, variable %q: %v; want bindAddr refused", source.file, source.variable, err)
		}
	}
}

// The address is one a listener can have, without the port: an IP address, or a
// host name. Whether the machine has it is only known when the server starts.
func TestTheAddressOfTheHTTPListenerHasToBeOne(t *testing.T) {
	const (
		withPort   = "has a port in it, and the port of the listener is the setting port"
		inBrackets = "is in brackets, which an IPv6 address has only in front of a port"
		noAddress  = "is not an IP address or a host name"
	)
	for addr, problem := range map[string]string{
		"": "", "  ": "", "127.0.0.1": "", " 127.0.0.1 ": "", "0.0.0.0": "", "10.0.0.7": "",
		"::": "", "::1": "", "2001:db8::1": "", "fe80::1%eth0": "", "::ffff:10.0.0.7": "",
		"localhost": "", "node-1": "", "node_1.example.com": "", "codeq-0.codeq-headless.queues.svc.": "", "7up.example": "",

		"127.0.0.1:8080": withPort, ":8080": withPort, "127.0.0.1:": withPort, "localhost:8080": withPort, "[::1]:8080": withPort, "node-1:http": withPort,
		"[::1]": inBrackets, "[2001:db8::1]": inBrackets, "[fe80::1%eth0]": inBrackets,
		"http://127.0.0.1": noAddress, "http://127.0.0.1:8080": noAddress, "127.0.0.1/8": noAddress, "256.0.0.1": noAddress, "127.1": noAddress,
		"8080": noAddress, "node 1": noAddress, "node-1,node-2": noAddress, "*": noAddress, ".": noAddress, "node..example": noAddress,
		"[node-1]": noAddress, "::1::": noAddress, strings.Repeat("a", 64): noAddress, strings.Repeat("a.", 128): noAddress,
	} {
		cfg := Config{Env: "dev", WorkerAudience: "w", Port: 8080, BindAddr: addr}
		invalid := errorsOf[*ValueError](cfg.Validate())
		switch {
		case problem == "" && len(invalid) != 0:
			t.Errorf("bindAddr %q is refused: %v", addr, invalid)
		case problem != "" && (len(invalid) != 1 || invalid[0].Error() != fmt.Sprintf("bindAddr %q %s", strings.TrimSpace(addr), problem)):
			t.Errorf("bindAddr %q: %v; want it refused because it %s", addr, invalid, problem)
		}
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
	for name, c := range map[string]struct {
		change func(*RaftConfig)
		want   []string
	}{
		"valid":               {func(*RaftConfig) {}, nil},
		"off":                 {func(r *RaftConfig) { *r = RaftConfig{BindAddr: "nowhere"} }, nil},
		"nothing but on":      {func(r *RaftConfig) { *r = RaftConfig{Enabled: true} }, []string{"raft.selfId", "raft.bindAddr"}},
		"not among the peers": {func(r *RaftConfig) { r.SelfID = "b" }, []string{"raft.selfId"}},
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
