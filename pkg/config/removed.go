package config

import (
	"fmt"
	"os"
)

// upgradingDoc is where each removal is explained to operators.
const upgradingDoc = "UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/main/UPGRADING.md)"

// RemovedKeyError reports a setting that a release removed and that the
// configuration still carries. Loading fails on it instead of ignoring it:
// an operator who still sets cluster.enabled expects a cluster, and a server
// that started without one would be a different deployment from the one the
// configuration describes.
//
// A load that meets several removed settings joins one RemovedKeyError per
// setting, so errors.As finds the first and the message lists them all.
type RemovedKeyError struct {
	// Key is the top-level key of the configuration file, or the name of
	// the environment variable when Env is true.
	Key string
	// Env reports that Key names an environment variable.
	Env bool
	// RemovedIn is the release that removed the setting.
	RemovedIn string
	// Replacement is the configuration key that takes over, or empty when
	// nothing replaces the setting and it is only to be deleted.
	Replacement string
	// Hint tells the operator what to do.
	Hint string
}

func (e *RemovedKeyError) Error() string {
	kind := "configuration key"
	if e.Env {
		kind = "environment variable"
	}
	return fmt.Sprintf("%s %q was removed in %s: %s; see %s", kind, e.Key, e.RemovedIn, e.Hint, upgradingDoc)
}

// removedSetting describes one removed setting; see RemovedKeyError.
type removedSetting struct {
	removedIn   string
	replacement string
	hint        string
}

const (
	releaseV060     = "v0.6.0"
	replacementRaft = "raft"
)

// The removed top-level keys of the configuration file.
const (
	keyCluster       = "cluster"
	keySharding      = "sharding"
	keyRedisAddr     = "redisAddr"
	keyRedisPassword = "redisPassword"
)

// The removed environment variables.
const (
	envClusterEnabled  = "CLUSTER_ENABLED"
	envClusterSelfID   = "CLUSTER_SELF_ID"
	envClusterGRPCAddr = "CLUSTER_GRPC_ADDR"
	envClusterNodes    = "CLUSTER_NODES"
)

// removedYAMLKeys are the top-level keys of the configuration file that no
// longer exist. Their presence is refused whatever the value: "cluster:
// {enabled: false}" still describes a mode the server no longer has.
var removedYAMLKeys = map[string]removedSetting{
	keyCluster: {
		removedIn:   releaseV060,
		replacement: replacementRaft,
		hint: "the static-ring cluster mode no longer exists; " +
			"replicate with Raft (the raft.* keys) or run a single node, and delete this key",
	},
	keySharding: {
		removedIn: releaseV060,
		hint: "it mapped commands and tenants to Redis shards and the server stopped reading it; " +
			"delete this key (numShards in persistenceConfig splits a node into Pebble shards)",
	},
	keyRedisAddr:     removedRedisSetting,
	keyRedisPassword: removedRedisSetting,
}

// removedRedisSetting is what the Redis connection keys report.
var removedRedisSetting = removedSetting{
	removedIn: releaseV060,
	hint:      "codeQ persists on Pebble and opens no Redis connection; delete this key",
}

// removedEnvVars are the environment variables that no longer exist, in the
// order they are reported. Only these names are refused, never a prefix:
// unrelated variables such as CLUSTER_NAME are common in container
// environments.
var removedEnvVars = []string{envClusterEnabled, envClusterSelfID, envClusterGRPCAddr, envClusterNodes}

// removedEnvSetting is what every entry of removedEnvVars reports.
var removedEnvSetting = removedSetting{
	removedIn:   releaseV060,
	replacement: replacementRaft,
	hint: "the static-ring cluster mode no longer exists; " +
		"replicate with Raft (the RAFT_* variables) or run a single node, and unset this variable",
}

// removedVariables returns an error for every removed variable the environment
// still sets. The keys of the file are looked at by checkKeys.
func removedVariables() []error {
	var errs []error
	for _, name := range removedEnvVars {
		// An empty variable sets nothing, as for every variable the
		// loader reads.
		if os.Getenv(name) != "" {
			errs = append(errs, removedEnvSetting.errorFor(name, true))
		}
	}
	return errs
}

func (s removedSetting) errorFor(key string, env bool) *RemovedKeyError {
	return &RemovedKeyError{Key: key, Env: env, RemovedIn: s.removedIn, Replacement: s.replacement, Hint: s.hint}
}
