package config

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
	// true. Env WEBHOOKS_DENY_PRIVATE_NETWORKS.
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

// DenyPrivate resolves DenyPrivateNetworks: true while it is not set.
func (w WebhooksConfig) DenyPrivate() bool {
	return w.DenyPrivateNetworks == nil || *w.DenyPrivateNetworks
}

// applyWebhooksEnv reads the overrides of the outbound policy.
func applyWebhooksEnv(env *environment, c *Config) {
	env.list(&c.Webhooks.AllowedSchemes, "WEBHOOKS_ALLOWED_SCHEMES")
	env.list(&c.Webhooks.AllowedHosts, "WEBHOOKS_ALLOWED_HOSTS")
	env.optionalBoolean(&c.Webhooks.DenyPrivateNetworks, "WEBHOOKS_DENY_PRIVATE_NETWORKS")
}

// applyWebhooksDefaults fills in the outbound policy. Its values are validated
// when the server builds the policy from them, before it opens anything.
func applyWebhooksDefaults(c *Config) {
	if len(c.Webhooks.AllowedSchemes) == 0 {
		c.Webhooks.AllowedSchemes = DefaultWebhookSchemes()
	}
	deny := c.Webhooks.DenyPrivate()
	c.Webhooks.DenyPrivateNetworks = &deny
}
