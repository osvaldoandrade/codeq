package config

import (
	"fmt"
	"slices"
	"strings"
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
// release ahead (ADR 0017). The settings of the two replicated catalogs still work;
// v1.0.0 removes them, because the cluster version does the same (ADR 0024).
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
			Message: fmt.Sprintf("configuration key %q (%s) is deprecated and v1.0.0 does not start with it: the cluster version turns %s on by itself; "+
				"delete this setting once GET /version shows clusterVersion 1 or above on every node; "+
				"see docs/upgrading.md (https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md)",
				catalog.key, catalog.variable, catalog.feature),
		})
	}
	return deprecated
}
