package config

import (
	"fmt"
	"os"
)

// upgradingDoc is where each removal is explained to operators.
const upgradingDoc = "UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md)"

// RemovedKeyError reports a setting that a release removed and that the
// configuration still carries. Loading fails on it instead of ignoring it:
// an operator who still sets cluster.enabled expects a cluster, and a server
// that started without one would be a different deployment from the one the
// configuration describes.
//
// A load that meets several removed settings joins one RemovedKeyError per
// setting, so errors.As finds the first and the message lists them all.
type RemovedKeyError struct {
	// Key is the key in the configuration file, such as raft.enabled for one
	// that is not at the top, or the name of the environment variable when Env is
	// true.
	Key string
	// Env reports that Key names an environment variable.
	Env bool
	// RemovedIn is the release that removed the setting.
	RemovedIn string
	// Replacement is the configuration key that takes over, or empty when
	// none does: Hint says whether there is something else to do than to
	// delete the setting.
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
	releaseV070     = "v0.7.0"
	releaseV090     = "v0.9.0"
	releaseV100     = "v1.0.0"
	replacementRaft = "raft"
)

// The removed keys of the configuration file.
const (
	keyCluster                     = "cluster"
	keySharding                    = "sharding"
	keyRedisAddr                   = "redisAddr"
	keyRedisPassword               = "redisPassword"
	keyAllowProducerAsWorker       = "allowProducerAsWorker"
	keySubscriptionMinInterval     = "subscriptionMinIntervalSeconds"
	keySubscriptionCleanupInterval = "subscriptionCleanupIntervalSeconds"
	keyLocalArtifactsDir           = "localArtifactsDir"
	keyTopicCatalogProtocol        = "raft.topicCatalogProtocol"
	keyScheduleCatalogProtocol     = "raft.scheduleCatalogProtocol"
	keyAllowedClockSkew            = "allowedClockSkewSeconds"
	keyIdentityServiceKey          = "identityServiceApiKey"
)

// The removed environment variables.
const (
	envClusterEnabled              = "CLUSTER_ENABLED"
	envClusterSelfID               = "CLUSTER_SELF_ID"
	envClusterGRPCAddr             = "CLUSTER_GRPC_ADDR"
	envClusterNodes                = "CLUSTER_NODES"
	envAllowProducerAsWorker       = "ALLOW_PRODUCER_AS_WORKER"
	envSubscriptionMinInterval     = "SUBSCRIPTION_MIN_INTERVAL_SECONDS"
	envSubscriptionCleanupInterval = "SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS"
	envLocalArtifactsDir           = "LOCAL_ARTIFACTS_DIR"
	envTopicCatalogProtocol        = "RAFT_TOPIC_CATALOG_PROTOCOL"
	envScheduleCatalogProtocol     = "RAFT_SCHEDULE_CATALOG_PROTOCOL"
	envAllowedClockSkew            = "ALLOWED_CLOCK_SKEW_SECONDS"
	envIdentityServiceKey          = "IDENTITY_SERVICE_API_KEY"
)

// removedYAMLKeys are the keys of the configuration file that no longer
// exist. Their presence is refused whatever the value: "cluster:
// {enabled: false}" still describes a mode the server no longer has. The
// exception is allowProducerAsWorker; see dropProducerAsWorker.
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
	keyRedisAddr:                   removedRedisSetting,
	keyRedisPassword:               removedRedisSetting,
	keySubscriptionMinInterval:     removedSubscriptionSetting,
	keySubscriptionCleanupInterval: removedSubscriptionSetting,
	keyLocalArtifactsDir:           removedArtifactsSetting,
	keyTopicCatalogProtocol:        removedCatalogSetting,
	keyScheduleCatalogProtocol:     removedCatalogSetting,
	keyAllowedClockSkew:            removedClockSkewSetting,
	keyIdentityServiceKey:          removedIdentityKeySetting,
}

// removedRedisSetting is what the Redis connection keys report.
var removedRedisSetting = removedSetting{
	removedIn: releaseV060,
	hint:      "codeQ persists on Pebble and opens no Redis connection; delete this key",
}

// removedSubscriptionSetting is what the settings of the queue-ready worker
// subscriptions report, as keys and as variables. Most who have them never chose
// a value: the Helm chart wrote both up to v0.7.0.
var removedSubscriptionSetting = removedSetting{
	removedIn: releaseV090,
	hint:      "the queue-ready worker subscriptions, which it belonged to, no longer exist; delete this setting",
}

// removedArtifactsSetting is what the directory of the files of results reports, as
// a key and as a variable. Whoever has it may have files there, so it says what comes
// of them.
var removedArtifactsSetting = removedSetting{
	removedIn: releaseV100,
	hint: "the server stores no files any more, a worker sends the url of each one with its result; " +
		"what is in the directory stays there; delete this setting",
}

// removedCatalogSetting is what the two switches of the replicated catalogs report,
// as keys and as variables. A cluster that is at version 0 has topics and schedules
// only because of them, so it says what to look at before they go.
var removedCatalogSetting = removedSetting{
	removedIn: releaseV100,
	hint: "the cluster version turns topics and schedules on by itself; " +
		"delete this setting once GET /version shows clusterVersion 1 or above on every node",
}

// removedClockSkewSetting and removedIdentityKeySetting are what the two settings
// without an effect report, as keys and as variables. Whoever has one believes that it
// does something.
var (
	removedClockSkewSetting = removedSetting{
		removedIn: releaseV100,
		hint:      "it had no effect, because a token is valid until its exp and not longer; delete this setting",
	}
	removedIdentityKeySetting = removedSetting{
		removedIn: releaseV100,
		hint:      "it had no effect; delete this setting",
	}
)

// removedEnvVars are the environment variables that no longer exist, in the
// order they are reported. Only these names are refused, never a prefix:
// unrelated variables such as CLUSTER_NAME are common in container
// environments.
var removedEnvVars = []struct {
	name    string
	removed removedSetting
}{
	{envClusterEnabled, removedClusterVariable},
	{envClusterSelfID, removedClusterVariable},
	{envClusterGRPCAddr, removedClusterVariable},
	{envClusterNodes, removedClusterVariable},
	{envSubscriptionMinInterval, removedSubscriptionSetting},
	{envSubscriptionCleanupInterval, removedSubscriptionSetting},
	{envLocalArtifactsDir, removedArtifactsSetting},
	{envTopicCatalogProtocol, removedCatalogSetting},
	{envScheduleCatalogProtocol, removedCatalogSetting},
	{envAllowedClockSkew, removedClockSkewSetting},
	{envIdentityServiceKey, removedIdentityKeySetting},
}

// removedClusterVariable is what every variable of the static ring reports.
var removedClusterVariable = removedSetting{
	removedIn:   releaseV060,
	replacement: replacementRaft,
	hint: "the static-ring cluster mode no longer exists; " +
		"replicate with Raft (the RAFT_* variables) or run a single node, and unset this variable",
}

// removedVariables returns an error for every removed variable the environment
// still sets. The keys of the file are looked at by checkKeys.
func removedVariables() []error {
	var errs []error
	for _, variable := range removedEnvVars {
		// An empty variable sets nothing, as for every variable the
		// loader reads.
		if os.Getenv(variable.name) != "" {
			errs = append(errs, variable.removed.errorFor(variable.name, true))
		}
	}
	return errs
}

// What an operator reads about allowProducerAsWorker, a switch for the whole
// installation, when the configuration has it on and when it has it off.
var (
	producerAsWorkerOn = removedSetting{
		removedIn: releaseV070,
		hint: "it let every token that may create tasks work on them too; give the tokens of your workers " +
			"the worker scopes they use and eventTypes, and delete this setting",
	}
	producerAsWorkerOff = removedSetting{
		removedIn: releaseV070,
		hint:      "it is off, which is how the server works without it; delete this setting",
	}
)

// dropProducerAsWorker decides what comes of a configuration that still has
// allowProducerAsWorker: in the file, or as a variable, which wins over the
// file as for every setting. With the setting on, the server would do less
// than the configuration says, so that is an error. With the setting off
// nothing changes, and Deprecations tells the operator to delete it. It names
// every place that has the setting: a true in the file that a variable turns
// off has to go together with the variable.
//
// Every other removed setting is refused whatever its value, "cluster:
// {enabled: false}" included. The difference is deliberate: the Helm chart and
// codeq install wrote this one whether or not anybody asked for it, and its false is
// what the server does anyway, so refusing it would stop operators who have nothing
// to decide. They wrote localArtifactsDir too, but every value of that one names a
// directory in which files can be.
func (c *Config) dropProducerAsWorker(inFile *bool) []error {
	env := &environment{get: os.Getenv}
	var inEnvironment *bool
	env.optionalBoolean(&inEnvironment, envAllowProducerAsWorker)

	on := inFile != nil && *inFile
	if inEnvironment != nil {
		on = *inEnvironment
	}
	errs := env.errs
	for _, place := range []struct {
		name  string
		env   bool
		value *bool
	}{
		{keyAllowProducerAsWorker, false, inFile},
		{envAllowProducerAsWorker, true, inEnvironment},
	} {
		switch {
		case place.value == nil:
		case !on:
			c.superfluous = append(c.superfluous, Deprecation{
				Setting: keyAllowProducerAsWorker,
				Message: producerAsWorkerOff.errorFor(place.name, place.env).Error(),
			})
		case *place.value:
			errs = append(errs, producerAsWorkerOn.errorFor(place.name, place.env))
		}
	}
	return errs
}

func (s removedSetting) errorFor(key string, env bool) *RemovedKeyError {
	return &RemovedKeyError{Key: key, Env: env, RemovedIn: s.removedIn, Replacement: s.replacement, Hint: s.hint}
}
