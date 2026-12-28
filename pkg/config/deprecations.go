package config

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// The keys of the settings that turn a replicated catalog on.
const (
	keyTopicCatalogProtocol    = "raft.topicCatalogProtocol"
	keyScheduleCatalogProtocol = "raft.scheduleCatalogProtocol"
)

// The variables that override them.
const (
	envTopicCatalogProtocol    = "RAFT_TOPIC_CATALOG_PROTOCOL"
	envScheduleCatalogProtocol = "RAFT_SCHEDULE_CATALOG_PROTOCOL"
)

// The settings of the queue-ready worker subscriptions, as keys and as
// variables.
const (
	keySubscriptionMinInterval     = "subscriptionMinIntervalSeconds"
	keySubscriptionCleanupInterval = "subscriptionCleanupIntervalSeconds"

	envSubscriptionMinInterval     = "SUBSCRIPTION_MIN_INTERVAL_SECONDS"
	envSubscriptionCleanupInterval = "SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS"
)

// Deprecation is a setting that a configuration has and should lose. Either it
// still works and a later release removes or ignores it, or a release has
// removed it and the server does without it, because the configuration asks for
// what the server does anyway.
type Deprecation struct {
	// Setting is its key in the configuration file.
	Setting string
	// Message is what the operator reads: which release removes the setting,
	// or removed it, and what to do.
	Message string
}

// Deprecations returns the deprecated settings that the configuration has. The
// server logs a warning for each one when it starts, and codeq-server
// --validate prints it. The release that removes a setting refuses to start with
// it when that would change what the server does, so the warning comes one
// release ahead (ADR 0017). The settings of the two replicated catalogs will be
// ignored: the cluster version does their work (ADR 0024). Those of the
// queue-ready worker subscriptions are removed with the subscriptions (ADR 0025).
func (c *Config) Deprecations() []Deprecation {
	deprecated := slices.Clone(c.superfluous)
	for _, catalog := range []struct{ key, variable, value, feature string }{
		{keyTopicCatalogProtocol, envTopicCatalogProtocol, c.Raft.TopicCatalogProtocol, "queue topics"},
		{keyScheduleCatalogProtocol, envScheduleCatalogProtocol, c.Raft.ScheduleCatalogProtocol, "recurring schedules"},
	} {
		if strings.TrimSpace(catalog.value) == "" {
			continue
		}
		deprecated = append(deprecated, Deprecation{
			Setting: catalog.key,
			Message: fmt.Sprintf("configuration key %q (%s) is deprecated and v0.8.0 ignores it: the cluster version turns %s on by itself; "+
				"delete this setting once GET /version shows clusterVersion 1 or above on every node; "+
				"see docs/upgrading.md (https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md)",
				catalog.key, catalog.variable, catalog.feature),
		})
	}
	return deprecated
}

// noteSubscriptionSettings adds a notice for each setting of the queue-ready
// worker subscriptions that the configuration has, among the keys of the file or
// as a variable. v0.9.0 refuses both settings whatever their value, as it does
// with every key that is gone, so a 0 and the value of the default count too.
// Once the defaults are filled in nothing tells those from a setting that is not
// there, so the loader looks before.
func (c *Config) noteSubscriptionSettings(keys map[string]yaml.Node) {
	for _, setting := range []struct{ key, variable, without string }{
		{keySubscriptionMinInterval, envSubscriptionMinInterval, "it has no effect"},
		{keySubscriptionCleanupInterval, envSubscriptionCleanupInterval, "without it the server removes expired subscriptions every 60 seconds"},
	} {
		if _, inFile := keys[setting.key]; !inFile && os.Getenv(setting.variable) == "" {
			continue
		}
		c.superfluous = append(c.superfluous, Deprecation{
			Setting: setting.key,
			Message: fmt.Sprintf("configuration key %q (%s) is deprecated and v0.9.0 refuses to start with it, whatever its value: "+
				"it belongs to the queue-ready worker subscriptions, which v0.9.0 removes; %s; delete this setting; "+
				"see docs/worker-subscriptions.md (https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md)",
				setting.key, setting.variable, setting.without),
		})
	}
}
