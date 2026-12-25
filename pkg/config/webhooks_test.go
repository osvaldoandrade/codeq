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
		// Not set: private networks are denied, and --validate shows it.
		if deny := cfg.Webhooks.DenyPrivateNetworks; deny == nil || !*deny || !cfg.Webhooks.DenyPrivate() {
			t.Errorf("%s: denyPrivateNetworks = %v, want true", name, deny)
		}
	}
	// So does a Config built in code that says nothing about it.
	if !(WebhooksConfig{}).DenyPrivate() {
		t.Error("the zero WebhooksConfig allows private networks")
	}
}

// TestHowLongAResultWebhookIsTried: a callback has 24 hours unless the file or
// the environment says otherwise. Nothing turns the window off.
func TestHowLongAResultWebhookIsTried(t *testing.T) {
	const file = "resultWebhookWindowSeconds: 3600"
	for name, tc := range map[string]struct {
		file, variable string
		want           int
	}{
		"nothing is set":    {"", "", 86_400},
		"the file":          {file, "", 3600},
		"the variable":      {"", "600", 600},
		"the variable wins": {file, "600", 600},
		"zero":              {"resultWebhookWindowSeconds: 0", "", 86_400},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RESULT_WEBHOOK_WINDOW_SECONDS", tc.variable)
			cfg, err := LoadConfig(writeConfig(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ResultWebhookWindowSeconds != tc.want {
				t.Errorf("the window is %d seconds, want %d", cfg.ResultWebhookWindowSeconds, tc.want)
			}
		})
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

	// An explicit false is kept.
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
