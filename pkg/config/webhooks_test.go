package config

import (
	"errors"
	"slices"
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

// TestHowLongAResultWebhookIsTried: a callback has 24 hours, and as many attempts as
// fit into them, unless the file or the environment says otherwise. Each setting
// stands for itself, and nothing turns the window off.
func TestHowLongAResultWebhookIsTried(t *testing.T) {
	type limits struct{ attempts, longestPause, window int }
	const file = "resultWebhookMaxAttempts: 5\nresultWebhookMaxBackoffSeconds: 60\nresultWebhookWindowSeconds: 3600"
	for name, tc := range map[string]struct {
		file, attempts, longestPause, window string
		want                                 limits
	}{
		"nothing is set":         {want: limits{0, 1800, 86_400}},
		"the file":               {file: file, want: limits{5, 60, 3600}},
		"only the attempts":      {file: "resultWebhookMaxAttempts: 5", want: limits{5, 1800, 86_400}},
		"only the longest pause": {file: "resultWebhookMaxBackoffSeconds: 60", want: limits{0, 60, 86_400}},
		"the variables":          {attempts: "7", longestPause: "300", window: "600", want: limits{7, 300, 600}},
		"the variables win":      {file: file, attempts: "0", longestPause: "300", window: "600", want: limits{0, 300, 600}},
		"zero and less": {
			file: "resultWebhookMaxAttempts: -1\nresultWebhookMaxBackoffSeconds: 0\nresultWebhookWindowSeconds: 0",
			want: limits{0, 1800, 86_400},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RESULT_WEBHOOK_MAX_ATTEMPTS", tc.attempts)
			t.Setenv("RESULT_WEBHOOK_MAX_BACKOFF_SECONDS", tc.longestPause)
			t.Setenv("RESULT_WEBHOOK_WINDOW_SECONDS", tc.window)
			cfg, err := LoadConfig(writeConfig(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := (limits{cfg.ResultWebhookMaxAttempts, cfg.ResultWebhookMaxBackoffSeconds, cfg.ResultWebhookWindowSeconds}); got != tc.want {
				t.Errorf("a callback has %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestProductionSignsItsCallbacks: they have no limit for their attempts by default,
// which does not mean that there are none.
func TestProductionSignsItsCallbacks(t *testing.T) {
	cfg := &Config{Env: envProd, ResultWebhookWindowSeconds: 86_400}
	if !slices.ContainsFunc(cfg.problems(), func(err error) bool {
		var value *ValueError
		return errors.As(err, &value) && value.Key == "webhookHmacSecret"
	}) {
		t.Errorf("production without a secret has the problems %v", cfg.problems())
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
