package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeConfig writes body as a configuration file and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// cleanEnvironment unsets, for the test, the removed variables that the shell
// running the tests may carry, so each test meets only what it sets.
func cleanEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range removedEnvVars {
		t.Setenv(name, "")
	}
}

// removedKeys returns every RemovedKeyError joined in err.
func removedKeys(err error) []*RemovedKeyError {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var all []*RemovedKeyError
		for _, inner := range joined.Unwrap() {
			all = append(all, removedKeys(inner)...)
		}
		return all
	}
	var removed *RemovedKeyError
	if errors.As(err, &removed) {
		return []*RemovedKeyError{removed}
	}
	return nil
}

// loaders are the two ways a configuration file is loaded; both must refuse
// a removed setting.
var loaders = map[string]func(string) (*Config, error){
	"LoadConfig":         LoadConfig,
	"LoadConfigOptional": LoadConfigOptional,
}

// theRemoved fails unless err is exactly one RemovedKeyError for key, and
// returns it.
func theRemoved(t *testing.T, err error, key string) *RemovedKeyError {
	t.Helper()
	found := removedKeys(err)
	if len(found) != 1 {
		t.Fatalf("got %d removed-key errors, want 1 for %q: %v", len(found), key, err)
	}
	if found[0].Key != key {
		t.Fatalf("removed key = %q, want %q", found[0].Key, key)
	}
	return found[0]
}

// requireRemoved fails unless err is exactly one RemovedKeyError for key.
func requireRemoved(t *testing.T, err error, key string) {
	t.Helper()
	_ = theRemoved(t, err, key)
}

// requireMessage checks the parts of the message an operator acts on: the
// setting, the release, where to read more and, when one exists, the
// replacement.
func requireMessage(t *testing.T, removed *RemovedKeyError, parts ...string) {
	t.Helper()
	message := removed.Error()
	for _, part := range append([]string{removed.Key, "v0.6.0", "UPGRADING.md"}, parts...) {
		if !strings.Contains(message, part) {
			t.Errorf("message %q does not mention %q", message, part)
		}
	}
}

func TestLoadRefusesTheRemovedClusterKey(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]string{
		"enabled":  "port: 8080\ncluster:\n  enabled: true\n  selfId: node-a\n  grpcAddr: \":9090\"\n  nodes:\n    - id: node-a\n      grpcAddr: node-a:9090\n",
		"disabled": "cluster:\n  enabled: false\n",
		"empty":    "cluster: {}\n",
		"null":     "port: 8080\ncluster:\n",
		// Content that never fit the removed struct is refused as a removed
		// key too, not as a type error.
		"scalar": "cluster: true\n",
		"list":   "cluster: [node-a, node-b]\n",
	}
	for name, document := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				cfg, err := load(writeConfig(t, document))
				if cfg != nil {
					t.Fatalf("a configuration with a removed key was loaded: %+v", cfg)
				}
				removed := theRemoved(t, err, "cluster")
				if removed.Env || removed.RemovedIn != "v0.6.0" || removed.Replacement != "raft" {
					t.Errorf("removed = %+v, want a v0.6.0 file key replaced by raft", removed)
				}
				requireMessage(t, removed, "configuration key", "Raft")
			})
		}
	}
}

// The Redis-era keys were read into the configuration and then never used.
// Nothing replaces them, so the error only says to delete them.
func TestLoadRefusesTheRemovedRedisEraKeys(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]struct {
		key      string
		document string
	}{
		"sharding enabled":     {"sharding", "sharding:\n  enabled: true\n  defaultShard: primary\n  backends:\n    primary:\n      address: shard-primary:6379\n"},
		"sharding disabled":    {"sharding", "port: 8080\nsharding:\n  enabled: false\n"},
		"sharding empty":       {"sharding", "sharding: {}\n"},
		"redisAddr":            {"redisAddr", "port: 8080\nredisAddr: \"localhost:6379\"\n"},
		"redisAddr empty":      {"redisAddr", "redisAddr: \"\"\n"},
		"redisPassword":        {"redisPassword", "redisPassword: secret\nport: 8080\n"},
		"redisPassword absent": {"redisPassword", "redisPassword:\n"},
		"sharding scalar":      {"sharding", "sharding: 4\n"},
		"redisAddr list":       {"redisAddr", "redisAddr: [a:6379, b:6379]\n"},
	}
	for name, c := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				cfg, err := load(writeConfig(t, c.document))
				if cfg != nil {
					t.Fatalf("a configuration with a removed key was loaded: %+v", cfg)
				}
				removed := theRemoved(t, err, c.key)
				if removed.Env || removed.RemovedIn != "v0.6.0" || removed.Replacement != "" {
					t.Errorf("removed = %+v, want a v0.6.0 file key with no replacement", removed)
				}
				requireMessage(t, removed, "configuration key", "delete this key")
			})
		}
	}
}

// The sharding error must not send the operator away without the way to
// split a node that does exist.
func TestTheShardingErrorNamesNumShards(t *testing.T) {
	cleanEnvironment(t)
	_, err := LoadConfig(writeConfig(t, "sharding:\n  enabled: true\n"))
	requireMessage(t, theRemoved(t, err, "sharding"), "numShards", "persistenceConfig")
}

func TestLoadRefusesTheRemovedClusterVariables(t *testing.T) {
	cleanEnvironment(t)
	variables := map[string]string{
		"CLUSTER_ENABLED":   "true",
		"CLUSTER_SELF_ID":   "node-a",
		"CLUSTER_GRPC_ADDR": ":9090",
		"CLUSTER_NODES":     "node-a=node-a:9090,node-b=node-b:9090",
	}
	for name, value := range variables {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			path := writeConfig(t, "port: 8080\n")
			for loaderName, load := range map[string]func() (*Config, error){
				"LoadConfig":                 func() (*Config, error) { return LoadConfig(path) },
				"LoadConfigOptional":         func() (*Config, error) { return LoadConfigOptional(path) },
				"LoadConfigOptional/no file": func() (*Config, error) { return LoadConfigOptional("") },
			} {
				cfg, err := load()
				if cfg != nil {
					t.Fatalf("%s loaded a configuration with %s set: %+v", loaderName, name, cfg)
				}
				removed := theRemoved(t, err, name)
				if !removed.Env || removed.RemovedIn != "v0.6.0" || removed.Replacement != "raft" {
					t.Errorf("%s: removed = %+v, want a v0.6.0 variable replaced by raft", loaderName, removed)
				}
				requireMessage(t, removed, "environment variable", "Raft")
			}
		})
	}
}

// A removed variable is refused for being set, not for what it says: the
// mode it would switch off no longer exists either.
func TestLoadRefusesARemovedVariableWhateverItsValue(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("CLUSTER_ENABLED", "false")
	_, err := LoadConfigOptional("")
	requireRemoved(t, err, "CLUSTER_ENABLED")
}

// An empty variable sets nothing for any variable the loader reads, and a
// name that only shares the prefix was never a setting.
func TestLoadIgnoresEmptyAndUnrelatedClusterVariables(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("CLUSTER_ENABLED", "")
	t.Setenv("CLUSTER_NODES", "")
	t.Setenv("CLUSTER_NAME", "prod-eu-1")
	if _, err := LoadConfigOptional(""); err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
}

func TestLoadReportsEveryRemovedSettingAtOnce(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("CLUSTER_SELF_ID", "node-a")
	t.Setenv("CLUSTER_ENABLED", "true")
	_, err := LoadConfig(writeConfig(t, "redisPassword: secret\ncluster:\n  enabled: true\nport: 8080\nsharding: {}\nredisAddr: localhost:6379\n"))
	var got []string
	for _, removed := range removedKeys(err) {
		got = append(got, removed.Key)
	}
	// The file first, in document order, then the variables in a fixed order.
	want := []string{"redisPassword", "cluster", "sharding", "redisAddr", "CLUSTER_ENABLED", "CLUSTER_SELF_ID"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("removed settings = %v, want %v (%v)", got, want, err)
	}
	var first *RemovedKeyError
	if !errors.As(err, &first) || first.Key != "redisPassword" {
		t.Fatalf("errors.As found %+v, want the first removed setting", first)
	}
	if lines := strings.Count(err.Error(), "\n") + 1; lines != len(want) {
		t.Errorf("the message has %d lines, want one per removed setting (%d):\n%v", lines, len(want), err)
	}
}

// The decoder applies a YAML merge to the configuration, so a removed key
// that arrives through one is as set as a key written in place. Written in
// place and merged in, it is still reported once.
func TestLoadRefusesARemovedKeyBroughtByAMerge(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]string{
		"alias":         "defaults: &defaults\n  cluster:\n    enabled: true\n<<: *defaults\nport: 8080\n",
		"sequence":      "a: &a\n  port: 8080\nb: &b\n  cluster: {}\n<<: [*a, *b]\n",
		"inline":        "<<: {cluster: {enabled: true}}\n",
		"and in place":  "defaults: &defaults\n  cluster: {}\n<<: *defaults\ncluster:\n  enabled: true\n",
		"nested merges": "a: &a\n  cluster: {}\nb: &b\n  <<: *a\n<<: *b\n",
		"merged twice":  "defaults: &defaults\n  cluster: {}\n<<: [*defaults, *defaults]\n",
		"from two maps": "a: &a\n  cluster: {}\nb: &b\n  cluster: {}\n<<: [*a, *b]\n",
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			_, err := LoadConfig(writeConfig(t, document))
			requireRemoved(t, err, "cluster")
		})
	}
}

// The decoder accepts a key that is not written as a plain word: an alias
// to a scalar, a base64 scalar, a scalar with a tag. Each of these sets the
// same field, so each is the removed key.
func TestLoadRefusesARemovedKeyHoweverItIsWritten(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]string{
		"alias":        "name: &name cluster\n*name : {enabled: true}\n",
		"base64":       "!!binary Y2x1c3Rlcg==: {enabled: true}\n",
		"tagged":       "!!str cluster: {enabled: true}\n",
		"merge-tagged": "!!merge cluster: {enabled: true}\n",
		"quoted":       "\"cluster\": {enabled: true}\n",
	}
	for name, document := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				_, err := load(writeConfig(t, document))
				requireRemoved(t, err, "cluster")
			})
		}
	}
}

// Only the top level of the file holds settings. The same word below
// another key, or inside a longer key, is not the removed setting, and the
// loader stays lenient about keys it does not know.
func TestLoadAcceptsACleanConfiguration(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]string{
		"typical": `
port: 8080
env: dev
persistenceProvider: pebble
raft:
  enabled: true
  selfId: node-1
  bindAddr: 10.0.0.1:7000
  peers:
    node-1: 10.0.0.1:7000
rateLimit:
  producer:
    requestsPerMinute: 1000
storage:
  admissionMaxUsedFraction: 0.9
`,
		"nested word":  "raft:\n  cluster: ignored\n  sharding: ignored\nrateLimit:\n  redisAddr: ignored\n  redisPassword: ignored\n",
		"longer key":   "clusterName: prod\nclusters: 3\nshardingMode: x\nredisAddress: y\n",
		"other case":   "Cluster: {}\nSharding: {}\nredisaddr: x\nRedisPassword: y\n",
		"quoted merge": "\"<<\": {cluster: {enabled: true}}\n",
		// Only the plain "<<" merges. With a tag on another key, or a string
		// tag on "<<", the decoder sees an unknown key and so does the loader.
		"tagged merge":   "!!str <<: {cluster: {enabled: true}}\n",
		"merge tag only": "!!merge other: {cluster: {enabled: true}}\n",
		"empty file":     "",
		"comment only":   "# nothing set\n",
	}
	for name, document := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				cfg, err := load(writeConfig(t, document))
				if err != nil || cfg == nil {
					t.Fatalf("clean configuration refused: %v", err)
				}
			})
		}
	}
	if cfg, err := LoadConfigOptional(""); err != nil || cfg == nil {
		t.Fatalf("no file and a clean environment refused: %v", err)
	}
}

// A file the decoder refuses reports the decoder's error and no removed key,
// whether it does not parse or parses and has a value of the wrong type.
func TestLoadReportsTheDecodeErrorBeforeRemovedKeys(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]string{
		"does not parse": "cluster:\n  enabled: true\n bad indentation\n",
		"wrong type":     "port: not-a-number\ncluster:\n  enabled: true\n",
	}
	for name, document := range documents {
		path := writeConfig(t, document)
		for loaderName, load := range loaders {
			_, err := load(path)
			if err == nil {
				t.Fatalf("%s: %s accepted the file", name, loaderName)
			}
			if found := removedKeys(err); len(found) != 0 {
				t.Errorf("%s: %s reported %v before the decoder's error", name, loaderName, found)
			}
		}
	}
}

// The example configurations shipped under deploy/ must not teach a setting
// that stops the server from starting.
func TestTheShippedExampleConfigurationsSetNoRemovedKey(t *testing.T) {
	cleanEnvironment(t)
	examples, err := filepath.Glob(filepath.Join("..", "..", "deploy", "config", "*.yml"))
	if err != nil || len(examples) == 0 {
		t.Fatalf("no example configuration found under deploy/config: %v", err)
	}
	for _, path := range examples {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if len(topLevelKeys(data)) == 0 {
			t.Errorf("%s: no top-level key was read; the check below would pass on anything", path)
		}
		if err := refuseRemoved(data); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestTopLevelKeys(t *testing.T) {
	cases := map[string]struct {
		document string
		want     string
	}{
		"document order":     {"port: 1\ncluster: {}\nenv: dev\n", "port,cluster,env"},
		"first document":     {"port: 1\n---\ncluster: {}\n", "port"},
		"merge then own key": {"base: &base\n  env: dev\n<<: *base\nport: 1\n", "base,env,port"},
		"key that is a list": {"? [a, b]\n: 1\nport: 1\n", "port"},
		"not a mapping":      {"- cluster\n", ""},
		"null":               {"~\n", ""},
		"empty":              {"", ""},
		"does not parse":     {"port: [1\n", ""},
	}
	for name, c := range cases {
		if got := strings.Join(topLevelKeys([]byte(c.document)), ","); got != c.want {
			t.Errorf("%s: keys = %q, want %q", name, got, c.want)
		}
	}
}

// The decoder follows a merge however deep it is nested, so the walk does
// too; it ends only where an anchor contains itself.
func TestTopLevelKeysFollowsNestedMergesAndEndsOnACycle(t *testing.T) {
	var nested strings.Builder
	nested.WriteString("l0: &l0\n  deepest: 1\n")
	const levels = 40
	for level := 1; level <= levels; level++ {
		fmt.Fprintf(&nested, "l%d: &l%d\n  <<: *l%d\n", level, level, level-1)
	}
	fmt.Fprintf(&nested, "<<: *l%d\n", levels)
	if keys := topLevelKeys([]byte(nested.String())); !slices.Contains(keys, "deepest") {
		t.Errorf("a key %d merges deep was not read: %v", levels, keys)
	}

	cyclic := "loop: &loop\n  <<: *loop\n  cluster: {}\n<<: *loop\nport: 1\n"
	if got := strings.Join(topLevelKeys([]byte(cyclic)), ","); got != "loop,cluster,port" {
		t.Errorf("keys of a self-containing anchor = %q, want loop,cluster,port", got)
	}
}
