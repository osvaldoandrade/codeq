package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// localReceivers lets a server call the receivers of a test, which listen on
// the loopback interface. The default refuses them.
func localReceivers() config.WebhooksConfig {
	deny := false
	return config.WebhooksConfig{DenyPrivateNetworks: &deny}
}

func TestNewWebhookPolicyFollowsTheSettings(t *testing.T) {
	// Private networks are denied unless the settings say otherwise.
	policy, err := newWebhookPolicy(&config.Config{Webhooks: config.WebhooksConfig{AllowedSchemes: []string{"https"}}})
	if err != nil {
		t.Fatal(err)
	}
	for raw, allowed := range map[string]bool{
		"https://hooks.example.com/a": true,
		"http://hooks.example.com/a":  false, // scheme
		"https://10.0.0.5/a":          false, // private address
	} {
		if err := policy.Check(raw); (err == nil) != allowed {
			t.Errorf("Check(%s) = %v, want allowed=%v", raw, err, allowed)
		}
	}
	// An explicit false allows every http(s) destination.
	open, err := newWebhookPolicy(&config.Config{Webhooks: localReceivers()})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"http://127.0.0.1:9000/hook", "https://hooks.example.com/a"} {
		if err := open.Check(raw); err != nil {
			t.Errorf("denyPrivateNetworks: false refused %s: %v", raw, err)
		}
	}
}

// TestInvalidWebhookSettingStopsTheStart: a setting that could never work is
// reported with its name before any store is opened.
func TestInvalidWebhookSettingStopsTheStart(t *testing.T) {
	for name, webhooks := range map[string]config.WebhooksConfig{
		"webhooks.allowedSchemes": {AllowedSchemes: []string{"ftp"}},
		"webhooks.allowedHosts":   {AllowedHosts: []string{"https://example.com/hook"}},
	} {
		dir := t.TempDir()
		persistence, err := json.Marshal(map[string]string{"path": dir + "/data"})
		if err != nil {
			t.Fatal(err)
		}
		app, err := NewApplication(&config.Config{PersistenceConfig: persistence, Webhooks: webhooks})
		if err == nil || app != nil || !strings.HasPrefix(err.Error(), name+":") {
			t.Fatalf("NewApplication with an invalid %s = %v, %v; want an error that names the setting", name, app, err)
		}
		if webhookpolicy.IsDenied(err) {
			t.Fatalf("a configuration error reads as a refused destination: %v", err)
		}
	}
}
