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
	t.Setenv(envAllowProducerAsWorker, "")
	for _, variable := range removedEnvVars {
		t.Setenv(variable.name, "")
	}
}

// errorsOf returns every error of type E joined in err, in order.
func errorsOf[E error](err error) []E {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var all []E
		for _, inner := range joined.Unwrap() {
			all = append(all, errorsOf[E](inner)...)
		}
		return all
	}
	var found E
	if errors.As(err, &found) {
		return []E{found}
	}
	return nil
}

// removedKeys returns every RemovedKeyError joined in err.
func removedKeys(err error) []*RemovedKeyError { return errorsOf[*RemovedKeyError](err) }

// invalidKeys returns the settings Validate refuses in cfg.
func invalidKeys(cfg *Config) []string {
	var keys []string
	for _, invalid := range errorsOf[*ValueError](cfg.Validate()) {
		keys = append(keys, invalid.Key)
	}
	return keys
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
	for _, part := range append([]string{removed.Key, removed.RemovedIn, "UPGRADING.md"}, parts...) {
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

// TestLoadRefusesTheSettingsOfWorkerSubscriptions whatever their value, as v0.8.0
// announced: also with the value of their default, with 0 and without a value, and
// however they get into the file. An empty variable sets nothing.
func TestLoadRefusesTheSettingsOfWorkerSubscriptions(t *testing.T) {
	const (
		minimum, minimumVariable = "subscriptionMinIntervalSeconds", "SUBSCRIPTION_MIN_INTERVAL_SECONDS"
		cleanup, cleanupVariable = "subscriptionCleanupIntervalSeconds", "SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS"
	)
	for name, tc := range map[string]struct {
		file             string
		minimum, cleanup string // the variables
		want             []string
	}{
		"nowhere":                  {file: "port: 8181"},
		"in the file":              {file: cleanup + ": 300\n" + minimum + ": 7", want: []string{cleanup, minimum}},
		"the defaults in the file": {file: minimum + ": 5\n" + cleanup + ": 60", want: []string{minimum, cleanup}},
		"zero":                     {file: minimum + ": 0", want: []string{minimum}},
		"a key without a value":    {file: cleanup + ":", want: []string{cleanup}},
		"a value of another type":  {file: minimum + ": soon", want: []string{minimum}},
		"a key that is merged in":  {file: "<<: {" + minimum + ": 7}", want: []string{minimum}},
		"in the environment":       {minimum: "7", cleanup: "0", want: []string{minimumVariable, cleanupVariable}},
		"in both places":           {file: cleanup + ": 60", cleanup: "60", want: []string{cleanup, cleanupVariable}},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnvironment(t)
			t.Setenv(minimumVariable, tc.minimum)
			t.Setenv(cleanupVariable, tc.cleanup)
			path := writeConfig(t, tc.file+"\n")
			for loader, load := range loaders {
				_, err := load(path)
				var got []string
				for _, removed := range removedKeys(err) {
					got = append(got, removed.Key)
					if isVariable := removed.Key == minimumVariable || removed.Key == cleanupVariable; removed.Env != isVariable || removed.RemovedIn != "v0.9.0" || removed.Replacement != "" {
						t.Errorf("%s: removed = %+v, want a setting of v0.9.0 that no other replaces", loader, removed)
					}
					requireMessage(t, removed, "worker subscriptions", "delete this setting")
				}
				if !slices.Equal(got, tc.want) || (err == nil) != (len(tc.want) == 0) {
					t.Errorf("%s: refused for %q, want %q alone (%v)", loader, got, tc.want, err)
				}
			}
		})
	}
}

// TestLoadRefusesTheSettingsThatV1Removed whatever their value, as v0.9.0 announced:
// in the file, also without a value, in the environment and in both. An empty variable
// sets nothing.
func TestLoadRefusesTheSettingsThatV1Removed(t *testing.T) {
	for _, setting := range []struct {
		key, variable, value string
		file                 string // with a verb for the value
		says                 []string
	}{
		{"localArtifactsDir", "LOCAL_ARTIFACTS_DIR", "/tmp/codeq-artifacts", "localArtifactsDir: %s\n", []string{"stores no files", "url", "stays there"}},
		{"raft.topicCatalogProtocol", "RAFT_TOPIC_CATALOG_PROTOCOL", "v1", "raft: {enabled: false, topicCatalogProtocol: %s}\n", []string{"clusterVersion 1"}},
		{"raft.scheduleCatalogProtocol", "RAFT_SCHEDULE_CATALOG_PROTOCOL", "v1", "raft: {enabled: false, scheduleCatalogProtocol: %s}\n", []string{"clusterVersion 1"}},
		{"allowedClockSkewSeconds", "ALLOWED_CLOCK_SKEW_SECONDS", "60", "allowedClockSkewSeconds: %s\n", []string{"no effect", "until its exp"}},
		{"identityServiceApiKey", "IDENTITY_SERVICE_API_KEY", "hunter2", "identityServiceApiKey: %s\n", []string{"no effect"}},
	} {
		for name, tc := range map[string]struct {
			file, env string
			want      []string
		}{
			"nowhere":         {},
			"in the file":     {file: fmt.Sprintf(setting.file, setting.value), want: []string{setting.key}},
			"without a value": {file: fmt.Sprintf(setting.file, ""), want: []string{setting.key}},
			"of another type": {file: fmt.Sprintf(setting.file, "[1]"), want: []string{setting.key}},
			"in a variable":   {env: setting.value, want: []string{setting.variable}},
			"in both places":  {file: fmt.Sprintf(setting.file, setting.value), env: setting.value, want: []string{setting.key, setting.variable}},
		} {
			t.Run(setting.key+"/"+name, func(t *testing.T) {
				cleanEnvironment(t)
				t.Setenv(setting.variable, tc.env)
				path := writeConfig(t, tc.file)
				for loader, load := range loaders {
					_, err := load(path)
					var got []string
					for _, removed := range removedKeys(err) {
						got = append(got, removed.Key)
						if removed.Env != (removed.Key == setting.variable) || removed.RemovedIn != "v1.0.0" || removed.Replacement != "" {
							t.Errorf("%s: removed = %+v, want a setting of v1.0.0 that no other replaces", loader, removed)
						}
						requireMessage(t, removed, append(setting.says, "delete this setting")...)
					}
					if err != nil && strings.Contains(err.Error(), "hunter2") {
						t.Errorf("%s: the message has a secret in it: %v", loader, err)
					}
					if !slices.Equal(got, tc.want) || (err == nil) != (len(tc.want) == 0) {
						t.Errorf("%s: refused for %q, want %q alone (%v)", loader, got, tc.want, err)
					}
				}
			})
		}
	}
}

func TestLoadReportsEveryRemovedSettingAtOnce(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("SUBSCRIPTION_MIN_INTERVAL_SECONDS", "5")
	t.Setenv("CLUSTER_SELF_ID", "node-a")
	t.Setenv("CLUSTER_ENABLED", "true")
	_, err := LoadConfig(writeConfig(t, "redisPassword: secret\ncluster:\n  enabled: true\nport: 8080\nsharding: {}\nredisAddr: localhost:6379\n"))
	var got []string
	for _, removed := range removedKeys(err) {
		got = append(got, removed.Key)
	}
	// The file first, in document order, then the variables in a fixed order.
	want := []string{"redisPassword", "cluster", "sharding", "redisAddr", "CLUSTER_ENABLED", "CLUSTER_SELF_ID", "SUBSCRIPTION_MIN_INTERVAL_SECONDS"}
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
		"empty file":   "",
		"comment only": "# nothing set\n",
		"separators":   "---\nport: 8080\n---\n",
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

// Only the top level of the file holds the removed settings. The same word
// below another key, or inside a longer key, never was one: it is refused as
// any key the server does not know, without advice about the old setting.
func TestAWordOfARemovedKeyElsewhereIsAnUnknownKey(t *testing.T) {
	cleanEnvironment(t)
	documents := map[string]struct{ document, key string }{
		"nested cluster":  {"raft:\n  cluster: x\n", "raft.cluster"},
		"nested redis":    {"rateLimit:\n  redisAddr: x\n", "rateLimit.redisAddr"},
		"longer key":      {"clusterName: prod\n", "clusterName"},
		"another case":    {"Cluster: {}\n", "Cluster"},
		"a quoted merge":  {"\"<<\": {cluster: {enabled: true}}\n", "<<"},
		"a list of rings": {"clusters: [a, b]\n", "clusters"},
		// Only the plain "<<" merges. With a tag on another key, or a string
		// tag on "<<", the decoder sees an unknown key and so does the loader.
		"tagged merge":   {"!!str <<: {cluster: {enabled: true}}\n", "<<"},
		"merge tag only": {"!!merge other: {cluster: {enabled: true}}\n", "other"},
	}
	for name, c := range documents {
		t.Run(name, func(t *testing.T) {
			_, err := LoadConfig(writeConfig(t, c.document))
			if found := removedKeys(err); len(found) != 0 {
				t.Errorf("reported as removed settings: %v", err)
			}
			var unknown *UnknownKeyError
			if !errors.As(err, &unknown) || unknown.Key != c.key {
				t.Errorf("error = %v, want an unknown key %q", err, c.key)
			}
		})
	}
}

// A file that does not parse reports the parse error alone: what its keys are
// is anybody's guess. One that parses reports every mistake, a value of the
// wrong type and a removed key alike.
func TestLoadReportsARemovedKeyWithEveryMistakeButBrokenSyntax(t *testing.T) {
	cleanEnvironment(t)
	for name, c := range map[string]struct {
		document string
		removed  int
	}{
		"does not parse": {"cluster:\n  enabled: true\n bad indentation\n", 0},
		"wrong type":     {"port: not-a-number\ncluster:\n  enabled: true\n", 1},
	} {
		path := writeConfig(t, c.document)
		for loaderName, load := range loaders {
			_, err := load(path)
			if found := errorsOf[*FileError](err); len(found) != 1 {
				t.Errorf("%s: %s returned %v, want one error of the decoder", name, loaderName, err)
			}
			if found := removedKeys(err); len(found) != c.removed {
				t.Errorf("%s: %s reported %v, want %d removed keys", name, loaderName, found, c.removed)
			}
		}
	}
}
