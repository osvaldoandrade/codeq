package callbacks

import (
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// TestInvalidWebhookSettingStopsTheStart: a setting that could never work is
// reported with its name before any store is opened.
func TestInvalidWebhookSettingStopsTheStart(t *testing.T) {
	t.Parallel()
	for name, webhooks := range map[string]node.WebhookSettings{
		"webhooks.allowedSchemes": {AllowedSchemes: []string{"ftp"}},
		"webhooks.allowedHosts":   {AllowedHosts: []string{"https://example.com/hook"}},
	} {
		settings := node.Basic(t.TempDir() + "/store")
		settings.Webhooks = webhooks
		var ended *node.EndedError
		if err := node.Configured(t, settings).Begin(); !errors.As(err, &ended) || ended.Status == 0 || !strings.Contains(ended.Log, name+":") {
			t.Fatalf("a start with an invalid %s = %v; want an error that names the setting", name, err)
		}
	}
}
