package config

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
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

// mergeTag is the tag of the YAML merge key, "<<".
const mergeTag = "!!merge"

// refuseRemoved fails when the configuration file or the environment still
// sets a removed setting. data is the file as read, nil when there is none.
// The YAML decoder cannot report these keys itself: it ignores every key
// that has no field in Config.
func refuseRemoved(data []byte) error {
	var errs []error
	reported := make(map[string]bool)
	for _, key := range topLevelKeys(data) {
		// A key written in place and merged in is still one setting.
		if setting, removed := removedYAMLKeys[key]; removed && !reported[key] {
			reported[key] = true
			errs = append(errs, setting.errorFor(key, false))
		}
	}
	for _, name := range removedEnvVars {
		// An empty variable sets nothing, as for every variable the
		// loader reads.
		if os.Getenv(name) != "" {
			errs = append(errs, removedEnvSetting.errorFor(name, true))
		}
	}
	return errors.Join(errs...)
}

func (s removedSetting) errorFor(key string, env bool) *RemovedKeyError {
	return &RemovedKeyError{Key: key, Env: env, RemovedIn: s.removedIn, Replacement: s.replacement, Hint: s.hint}
}

// topLevelKeys returns the keys of the document's root mapping in document
// order, including the keys a YAML merge ("<<") brings to the top level,
// because the decoder applies those to Config too. A document that does not
// parse yields no keys; the caller has already reported that error.
func topLevelKeys(data []byte) []string {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	walk := keyWalk{seen: make(map[*yaml.Node]bool)}
	walk.mapping(doc.Content[0])
	return walk.keys
}

// keyWalk collects the keys of a mapping and of the mappings merged into it.
type keyWalk struct {
	keys []string
	// seen ends the walk at an anchor that contains itself.
	seen map[*yaml.Node]bool
}

func (w *keyWalk) mapping(node *yaml.Node) {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode || w.seen[node] {
		return
	}
	w.seen[node] = true
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if isMergeKey(key) {
			w.merged(value)
			continue
		}
		// The key is read the way the decoder reads it, so an alias is
		// followed and a tagged scalar is converted. A key that is no
		// string for the decoder names no setting.
		var name string
		if key.Decode(&name) == nil {
			w.keys = append(w.keys, name)
		}
	}
}

// isMergeKey reports whether key is the YAML merge key. It is the decoder's
// own test: the scalar "<<" that no tag turns into something else.
func isMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" &&
		(key.Tag == "" || key.Tag == "!" || key.ShortTag() == mergeTag)
}

// merged reads the value of a merge key: one mapping, or a sequence of
// mappings, each usually given as an alias.
func (w *keyWalk) merged(value *yaml.Node) {
	if value.Kind == yaml.SequenceNode {
		for _, item := range value.Content {
			w.mapping(item)
		}
		return
	}
	w.mapping(value)
}
