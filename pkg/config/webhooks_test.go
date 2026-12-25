package config

import (
	"strings"
	"testing"
)

func TestWebhooksDefaults(t *testing.T) {
	for name, load := range map[string]func() (*Config, error){
		"no file":    func() (*Config, error) { return LoadConfigOptional("") },
		"empty file": func() (*Config, error) { return LoadConfig(writeConfig(t, "")) },
	} {
		cfg, err := load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.Join(cfg.Webhooks.AllowedSchemes, ","); got != "http,https" {
			t.Errorf("%s: allowedSchemes = %q, want http,https", name, got)
		}
		if len(cfg.Webhooks.AllowedHosts) != 0 {
			t.Errorf("%s: allowedHosts = %v, want none (any host)", name, cfg.Webhooks.AllowedHosts)
		}
		// Not set: private networks are not denied in this release.
		if cfg.Webhooks.DenyPrivateNetworks != nil || cfg.Webhooks.DenyPrivate() {
			t.Errorf("%s: denyPrivateNetworks = %v, want it unset and resolved to false", name, cfg.Webhooks.DenyPrivateNetworks)
		}
	}
	// A Config built in code has no policy to speak of either.
	if (WebhooksConfig{}).DenyPrivate() {
		t.Error("the zero WebhooksConfig denies private networks")
	}
}

func TestWebhooksYAML(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
webhooks:
  allowedSchemes: [https]
  allowedHosts:
    - hooks.example.com
    - "*.svc.cluster.local"
  denyPrivateNetworks: true
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Webhooks.AllowedSchemes, ","); got != "https" {
		t.Errorf("allowedSchemes = %q", got)
	}
	if got := strings.Join(cfg.Webhooks.AllowedHosts, ","); got != "hooks.example.com,*.svc.cluster.local" {
		t.Errorf("allowedHosts = %q", got)
	}
	if !cfg.Webhooks.DenyPrivate() {
		t.Error("denyPrivateNetworks: true was not read")
	}

	// An explicit false is remembered as set, so it survives the release
	// that changes the default.
	cfg, err = LoadConfig(writeConfig(t, "webhooks:\n  denyPrivateNetworks: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Webhooks.DenyPrivateNetworks == nil || cfg.Webhooks.DenyPrivate() {
		t.Errorf("denyPrivateNetworks: false read as %v", cfg.Webhooks.DenyPrivateNetworks)
	}
}

func TestWebhooksEnvOverrides(t *testing.T) {
	path := writeConfig(t, "webhooks:\n  allowedSchemes: [http]\n  allowedHosts: [from-file.example]\n  denyPrivateNetworks: false\n")
	t.Setenv("WEBHOOKS_ALLOWED_SCHEMES", " https , ")
	t.Setenv("WEBHOOKS_ALLOWED_HOSTS", "a.example, *.b.example ,,10.0.0.5")
	t.Setenv("WEBHOOKS_DENY_PRIVATE_NETWORKS", "true")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Webhooks.AllowedSchemes, ","); got != "https" {
		t.Errorf("allowedSchemes = %q, want the environment value", got)
	}
	if got := strings.Join(cfg.Webhooks.AllowedHosts, ","); got != "a.example,*.b.example,10.0.0.5" {
		t.Errorf("allowedHosts = %q, want the environment value without blanks", got)
	}
	if !cfg.Webhooks.DenyPrivate() {
		t.Error("WEBHOOKS_DENY_PRIVATE_NETWORKS=true did not override the file")
	}

	// A list with nothing in it does not empty the one of the file: without
	// allowed hosts any host is allowed.
	t.Setenv("WEBHOOKS_ALLOWED_HOSTS", " , ")
	if cfg, err = LoadConfig(path); err != nil || strings.Join(cfg.Webhooks.AllowedHosts, ",") != "from-file.example" {
		t.Errorf("allowedHosts = %v, %v; want the list of the file", cfg, err)
	}
	t.Setenv("WEBHOOKS_DENY_PRIVATE_NETWORKS", "off")
	if _, err := LoadConfig(path); len(errorsOf[*EnvError](err)) != 1 {
		t.Errorf("WEBHOOKS_DENY_PRIVATE_NETWORKS=off: error = %v, want one", err)
	}

	for value, want := range map[string]bool{"false": false, "0": false, "no": false, "TRUE": true, "1": true, "yes": true} {
		t.Setenv("WEBHOOKS_DENY_PRIVATE_NETWORKS", value)
		cfg, err := LoadConfig(writeConfig(t, "webhooks:\n  denyPrivateNetworks: true\n"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Webhooks.DenyPrivateNetworks == nil || cfg.Webhooks.DenyPrivate() != want {
			t.Errorf("WEBHOOKS_DENY_PRIVATE_NETWORKS=%s: %v, want it set to %v", value, cfg.Webhooks.DenyPrivateNetworks, want)
		}
	}
}
