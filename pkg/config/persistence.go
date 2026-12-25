package config

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// providerPebble is the only persistence backend CodeQ opens.
const providerPebble = "pebble"

// defaultPebblePath is the data directory of a persistenceConfig that names
// none. Without any persistenceConfig the loader picks a directory instead.
const defaultPebblePath = "./codeq-pebble"

const keyPersistenceConfig = "persistenceConfig"

// PebbleConfig is persistenceConfig as the server reads it.
type PebbleConfig struct {
	// Path is the data directory. The server creates it when it is missing
	// and holds a lock on it while it runs. Unset is ./codeq-pebble.
	Path string `json:"path" yaml:"path"`
	// FsyncOnCommit makes every commit reach the disk before it is
	// acknowledged. Off, the default, is faster and an unclean shutdown
	// loses the last commits.
	FsyncOnCommit bool `json:"fsyncOnCommit" yaml:"fsyncOnCommit"`
	// NumShards is how many independent Pebble stores hold the data, under
	// Path/shard<i>. 0 and 1 are one store in Path itself. Every task is
	// routed by hash(task_id) % NumShards, so compaction, the commit
	// pipeline and writes run in parallel across the shards.
	NumShards int `json:"numShards" yaml:"numShards"`
}

// Pebble returns PersistenceConfig decoded, with its defaults filled in. It
// fails with the same errors as Validate.
func (c *Config) Pebble() (PebbleConfig, error) {
	p, errs := decodePebble(c.PersistenceConfig)
	if len(errs) > 0 {
		return PebbleConfig{}, errors.Join(errs...)
	}
	if p.Path == "" {
		p.Path = defaultPebblePath
	}
	p.NumShards = max(p.NumShards, 1)
	return p, nil
}

// decodePebble refuses a key that does not exist, as the loader does for the
// rest of the file: a misspelled fsyncOnCommit is durability the operator
// asked for and does not have.
func decodePebble(data json.RawMessage) (PebbleConfig, []error) {
	var p PebbleConfig
	if len(data) == 0 {
		return p, nil
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(data, &block); err != nil {
		return p, []error{&ValueError{Key: keyPersistenceConfig, Problem: "must be a mapping (in a variable, a JSON object)"}}
	}
	var errs []error
	settings := settingsOf(reflect.TypeFor[PebbleConfig]())
	for _, key := range slices.Sorted(maps.Keys(block)) {
		known := false
		for setting := range settings {
			// encoding/json does not mind the case of a key.
			known = known || strings.EqualFold(setting, key)
		}
		if !known {
			errs = append(errs, &UnknownKeyError{Key: keyPersistenceConfig + "." + key})
		}
	}
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal(data, &p); errors.As(err, &mismatch) {
		errs = append(errs, &ValueError{Key: keyPersistenceConfig + "." + mismatch.Field, Problem: "must be " + kindName(mismatch.Type)})
	}
	if p.NumShards < 0 {
		errs = append(errs, &ValueError{Key: keyPersistenceConfig + ".numShards", Problem: "must not be negative"})
	}
	return p, errs
}

// kindName says in words what a setting of type t takes.
func kindName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "true or false"
	case reflect.Int:
		return "a whole number"
	default:
		return "a string"
	}
}
