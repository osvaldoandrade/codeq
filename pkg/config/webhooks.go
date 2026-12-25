package config

import (
	"strings"
)

// WebhooksConfig is the outbound policy for the URLs clients ask the server
// to call: the webhook of a task or a schedule and the callback URL of a
// subscription. The server applies it when such a URL is registered and
// again when it makes the call (see internal/webhookpolicy).
type WebhooksConfig struct {
	// AllowedSchemes lists the URL schemes a destination may use, among
	// http and https. Unset allows both.
	// Env WEBHOOKS_ALLOWED_SCHEMES, comma-separated.
	AllowedSchemes []string `yaml:"allowedSchemes"`
	// AllowedHosts, when not empty, lists the only hosts a destination may
	// name: an exact host or IP address, or "*.suffix" for every host under
	// a domain. A host it names is allowed whatever address it has. Unset
	// allows any host. Env WEBHOOKS_ALLOWED_HOSTS, comma-separated.
	AllowedHosts []string `yaml:"allowedHosts"`
	// DenyPrivateNetworks refuses a destination that AllowedHosts does not
	// name when it is, or resolves to, a loopback, private, link-local,
	// unique-local, carrier-grade NAT or unspecified address. Unset is
	// false in this release and true from v0.6.0; set it to keep either
	// behavior across the upgrade. Env WEBHOOKS_DENY_PRIVATE_NETWORKS.
	DenyPrivateNetworks *bool `yaml:"denyPrivateNetworks"`
}

// The schemes a callback destination can use at all.
const (
	webhookSchemeHTTP  = "http"
	webhookSchemeHTTPS = "https"
)

// DefaultWebhookSchemes are the schemes a destination may use when
// webhooks.allowedSchemes is not set.
func DefaultWebhookSchemes() []string { return []string{webhookSchemeHTTP, webhookSchemeHTTPS} }

// DenyPrivate resolves DenyPrivateNetworks: false while it is not set.
func (w WebhooksConfig) DenyPrivate() bool {
	return w.DenyPrivateNetworks != nil && *w.DenyPrivateNetworks
}

// applyWebhooksEnvAndDefaults is called by applyEnvAndDefaults. The values
// are validated when the server builds its policy from them, so a mistake
// stops the start with the name of the setting.
func applyWebhooksEnvAndDefaults(c *Config) {
	if v, ok := lookupNonEmpty("WEBHOOKS_ALLOWED_SCHEMES"); ok {
		c.Webhooks.AllowedSchemes = splitList(v)
	}
	if v, ok := lookupNonEmpty("WEBHOOKS_ALLOWED_HOSTS"); ok {
		c.Webhooks.AllowedHosts = splitList(v)
	}
	if v, ok := lookupNonEmpty("WEBHOOKS_DENY_PRIVATE_NETWORKS"); ok {
		deny := strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
		c.Webhooks.DenyPrivateNetworks = &deny
	}
	if len(c.Webhooks.AllowedSchemes) == 0 {
		c.Webhooks.AllowedSchemes = DefaultWebhookSchemes()
	}
}

// splitList splits a comma-separated environment value, dropping blanks.
func splitList(v string) []string {
	out := make([]string, 0, strings.Count(v, ",")+1)
	for part := range strings.SplitSeq(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
