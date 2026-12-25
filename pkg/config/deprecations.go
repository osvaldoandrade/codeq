package config

import "strings"

// removalRelease is the release that removes the configuration reported by
// Deprecations. UPGRADING.md says what to do before installing it.
const removalRelease = "v0.6.0"

// Deprecations returns one message for each group of configuration keys that
// is set and that the next release removes. The server logs them as warnings
// at startup and starts as before; Validate does not report them. The release
// that removes a key refuses to start with it, so the notice comes one
// release ahead (ADR 0017).
//
// A key set to its zero value cannot be told from an absent one and is not
// reported.
func (c *Config) Deprecations() []string {
	var msgs []string
	if clusterConfigured(c.Cluster) {
		msgs = append(msgs, "cluster.* (CLUSTER_* in the environment) is set: "+removalRelease+
			" removes the static-ring cluster mode, and a server configured with it will refuse to start."+
			" Move to Raft (raft.*) or to a single node before upgrading. See UPGRADING.md")
	}
	if shardingConfigured(c.Sharding) {
		msgs = append(msgs, "sharding.* is set: the keys are unused, "+removalRelease+
			" removes them, and a server configured with them will refuse to start."+
			" Delete them; Pebble shards (numShards in persistenceConfig) are not affected. See UPGRADING.md")
	}
	if strings.TrimSpace(c.RedisAddr) != "" {
		msgs = append(msgs, unusedKeyNotice("redisAddr"))
	}
	if strings.TrimSpace(c.RedisPassword) != "" {
		msgs = append(msgs, unusedKeyNotice("redisPassword"))
	}
	return msgs
}

// clusterConfigured reports whether any part of the cluster block is set,
// enabled or not: the next release refuses the keys, not only the mode.
func clusterConfigured(c ClusterConfig) bool {
	return c.Enabled || c.SelfID != "" || c.GRPCAddr != "" || len(c.Nodes) > 0
}

// shardingConfigured reports whether any part of the sharding block is set.
func shardingConfigured(s ShardingConfig) bool {
	return s.Enabled || s.DefaultShard != "" ||
		len(s.CommandMappings) > 0 || len(s.TenantOverrides) > 0 || len(s.Backends) > 0
}

// unusedKeyNotice is the message for one top-level key that nothing reads.
func unusedKeyNotice(key string) string {
	return key + " is set: the key is unused, " + removalRelease +
		" removes it, and a server configured with it will refuse to start. Delete it. See UPGRADING.md"
}
