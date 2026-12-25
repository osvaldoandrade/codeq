package config

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func TestPebbleDecodesThePersistenceConfig(t *testing.T) {
	for name, c := range map[string]struct {
		block string
		want  PebbleConfig
	}{
		"nothing":         {"", PebbleConfig{Path: "./codeq-pebble", SyncIntervalMS: 100, NumShards: 1}},
		"null":            {"null", PebbleConfig{Path: "./codeq-pebble", SyncIntervalMS: 100, NumShards: 1}},
		"path only":       {`{"path":"/data"}`, PebbleConfig{Path: "/data", SyncIntervalMS: 100, NumShards: 1}},
		"no path":         {`{"numShards":4}`, PebbleConfig{Path: "./codeq-pebble", SyncIntervalMS: 100, NumShards: 4}},
		"zero shards":     {`{"path":"/data","numShards":0}`, PebbleConfig{Path: "/data", SyncIntervalMS: 100, NumShards: 1}},
		"no sync":         {`{"path":"/data","syncIntervalMs":0}`, PebbleConfig{Path: "/data", NumShards: 1}},
		"null sync":       {`{"path":"/data","syncIntervalMs":null}`, PebbleConfig{Path: "/data", SyncIntervalMS: 100, NumShards: 1}},
		"everything":      {`{"path":"/data","fsyncOnCommit":true,"syncIntervalMs":250,"numShards":8}`, PebbleConfig{Path: "/data", FsyncOnCommit: true, SyncIntervalMS: 250, NumShards: 8}},
		"keys in capital": {`{"PATH":"/data","NumShards":2}`, PebbleConfig{Path: "/data", SyncIntervalMS: 100, NumShards: 2}},
	} {
		cfg := &Config{PersistenceConfig: json.RawMessage(c.block)}
		got, err := cfg.Pebble()
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, c.want)
		}
	}
}

// A Raft cluster keeps what it acknowledges unless its operator says otherwise.
// What the operator says counts in both modes.
func TestRaftSyncsUnlessToldNotTo(t *testing.T) {
	for name, c := range map[string]struct {
		block           string
		raft, withoutIt bool
	}{
		"no block":     {``, true, false},
		"a null block": {`null`, true, false},
		"unset":        {`{"path":"/data","numShards":4}`, true, false},
		"null":         {`{"fsyncOnCommit":null}`, true, false},
		"true":         {`{"fsyncOnCommit":true}`, true, true},
		"false":        {`{"fsyncOnCommit":false}`, false, false},
		"in capitals":  {`{"FSYNCONCOMMIT":false}`, false, false},
	} {
		for enabled, want := range map[bool]bool{true: c.raft, false: c.withoutIt} {
			cfg := &Config{PersistenceConfig: json.RawMessage(c.block), Raft: RaftConfig{Enabled: enabled}}
			got, err := cfg.Pebble()
			if err != nil || got.FsyncOnCommit != want {
				t.Errorf("%s, raft.enabled %t: fsyncOnCommit %t, %v; want %t", name, enabled, got.FsyncOnCommit, err, want)
			}
		}
	}
}

// The two settings can come from different places: a file from before the
// cluster, and a variable that turns Raft on.
func TestRaftFromTheEnvironmentSyncsToo(t *testing.T) {
	cleanEnvironment(t)
	for value, want := range map[string]bool{"true": true, "false": false} {
		t.Setenv("RAFT_ENABLED", value)
		for name, load := range map[string]func() (*Config, error){
			"without a file": func() (*Config, error) { return LoadConfigOptional("") },
			"with a file": func() (*Config, error) {
				return LoadConfig(writeConfig(t, "persistenceConfig: {path: /data}\n"))
			},
		} {
			cfg, err := load()
			if err != nil {
				t.Fatal(err)
			}
			if got, err := cfg.Pebble(); err != nil || got.FsyncOnCommit != want {
				t.Errorf("%s, RAFT_ENABLED=%s: fsyncOnCommit %t, %v; want %t", name, value, got.FsyncOnCommit, err, want)
			}
		}
	}
}

// A misspelled fsyncOnCommit would run without the durability the operator
// asked for, so a key of this block is held to the rule of the others, in the
// file and in PERSISTENCE_CONFIG alike.
func TestPebbleRefusesWhatItDoesNotKnow(t *testing.T) {
	for name, c := range map[string]struct {
		block   string
		unknown []string
		invalid []string
	}{
		"unknown keys":    {`{"path":"/data","fsyncOnComit":true,"addr":"x"}`, []string{"persistenceConfig.addr", "persistenceConfig.fsyncOnComit"}, nil},
		"a word":          {`{"numShards":"four"}`, nil, []string{"persistenceConfig.numShards"}},
		"a fraction":      {`{"numShards":1.5}`, nil, []string{"persistenceConfig.numShards"}},
		"negative":        {`{"numShards":-1}`, nil, []string{"persistenceConfig.numShards"}},
		"no boolean":      {`{"fsyncOnCommit":"yes"}`, nil, []string{"persistenceConfig.fsyncOnCommit"}},
		"a duration":      {`{"syncIntervalMs":"100ms"}`, nil, []string{"persistenceConfig.syncIntervalMs"}},
		"before now":      {`{"syncIntervalMs":-1}`, nil, []string{"persistenceConfig.syncIntervalMs"}},
		"two negatives":   {`{"syncIntervalMs":-1,"numShards":-1}`, nil, []string{"persistenceConfig.syncIntervalMs", "persistenceConfig.numShards"}},
		"no text":         {`{"path":7}`, nil, []string{"persistenceConfig.path"}},
		"both kinds":      {`{"shards":4,"path":7}`, []string{"persistenceConfig.shards"}, []string{"persistenceConfig.path"}},
		"a list":          {`["/data"]`, nil, []string{"persistenceConfig"}},
		"a string":        {`"/data"`, nil, []string{"persistenceConfig"}},
		"not JSON at all": {`path=/data`, nil, []string{"persistenceConfig"}},
	} {
		cfg := &Config{Env: "dev", WorkerAudience: "w", PersistenceConfig: json.RawMessage(c.block)}
		_, err := cfg.Pebble()
		for from, err := range map[string]error{"Pebble": err, "Validate": cfg.Validate()} {
			var unknown, invalid []string
			for _, e := range errorsOf[*UnknownKeyError](err) {
				unknown = append(unknown, e.Key)
			}
			for _, e := range errorsOf[*ValueError](err) {
				invalid = append(invalid, e.Key)
			}
			if !slices.Equal(unknown, c.unknown) || !slices.Equal(invalid, c.invalid) {
				t.Errorf("%s: %s reports unknown %v and invalid %v, want %v and %v (%v)", name, from, unknown, invalid, c.unknown, c.invalid, err)
			}
		}
	}
}

// The block belongs to the provider. For another one the only thing worth
// saying is that it does not exist.
func TestAnUnsupportedProviderIsTheOnlyPersistenceError(t *testing.T) {
	cfg := &Config{Env: "dev", WorkerAudience: "w", PersistenceProvider: "redis", PersistenceConfig: json.RawMessage(`{"addr":"x"}`)}
	var invalid *ValueError
	err := cfg.Validate()
	if !errors.As(err, &invalid) || invalid.Key != "persistenceProvider" || len(errorsOf[*UnknownKeyError](err)) != 0 {
		t.Errorf("Validate() = %v, want only the provider refused", err)
	}
}
