package config

import (
	"os"
	"path/filepath"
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

// TestLoadConfigOptional_FileNotExist tests loading when file does not exist
func TestLoadConfigOptional_FileNotExist(t *testing.T) {
	// Use a non-existent path within a valid temp directory for cross-platform compatibility
	nonExistentPath := filepath.Join(t.TempDir(), "config-does-not-exist.yaml")

	cfg, err := LoadConfigOptional(nonExistentPath)
	if err != nil {
		t.Fatalf("LoadConfigOptional with non-existent file should not error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Expected non-nil config")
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
env: "test"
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
	if cfg.Env != "test" {
		t.Errorf("Expected Env='test', got %q", cfg.Env)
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
