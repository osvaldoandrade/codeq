// Package datadir knows what a data directory holds and refuses one that the
// configuration does not describe (ADR 0024).
//
// The number of shards decides where a node keeps its Pebble stores, and in
// which of them each task lives. A node started with another number than the
// one its directory was created with would open empty stores next to the ones
// that hold the tasks, or look for a task in the wrong store. So every store
// carries a Marker that says which store of which directory it is.
package datadir

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
)

// PebbleFormat is the format version of every Pebble store of codeQ. It is
// the version the stores of all releases so far have. It is set explicitly so
// that installing a new binary, with whatever Pebble it was built with, never
// rewrites a store in a way the previous release cannot open.
//
// It is raised only together with the cluster version: a release that needs a
// newer format introduces a feature for it (internal/core/clusterversion) and
// ratchets the open stores (pebble.DB.RatchetFormatMajorVersion) once that
// feature is enabled, when no member can go back to the previous release.
const PebbleFormat = pebbledb.FormatMostCompatible

// ShardPath is the directory of one Pebble store. A single shard lives in the
// data directory itself and several live in shard0, shard1 and so on inside
// it, so moving between one shard and several changes the layout.
func ShardPath(path string, numShards, index int) string {
	if numShards > 1 {
		return fmt.Sprintf("%s/shard%d", path, index)
	}
	return path
}

// layout is which stores a directory holds.
type layout struct {
	// root says that there is a store where a single shard lives.
	root bool
	// shards holds every i for which shard<i> has a store, in order.
	shards []int
}

var shardDirectory = regexp.MustCompile(`^shard(0|[1-9][0-9]*)$`)

// readLayout looks for stores without opening any.
func readLayout(path string) (layout, error) {
	var found layout
	var err error
	if found.root, err = holdsStore(path); err != nil {
		return layout{}, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return layout{}, fmt.Errorf("read data directory: %w", err)
	}
	for _, entry := range entries {
		match := shardDirectory.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		index, err := strconv.Atoi(match[1])
		if err != nil {
			continue // no number of shards is that large
		}
		store, err := holdsStore(filepath.Join(path, entry.Name()))
		if err != nil {
			return layout{}, err
		}
		if store {
			found.shards = append(found.shards, index)
		}
	}
	slices.Sort(found.shards)
	return found, nil
}

// holdsStore reports whether dir is a directory with a Pebble store in it.
func holdsStore(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return false, fmt.Errorf("read data directory: %w", err)
	}
	if !info.IsDir() {
		return false, nil
	}
	desc, err := pebbledb.Peek(dir, vfs.Default)
	if err != nil {
		return false, fmt.Errorf("look for a store in %s: %w", dir, err)
	}
	return desc.Exists, nil
}

func (l layout) empty() bool { return !l.root && len(l.shards) == 0 }

// count is how many shards the shard<i> directories were created for. A gap
// does not lower it: shard3 is only ever created next to shard0 to shard2.
func (l layout) count() int {
	if len(l.shards) == 0 {
		return 0
	}
	return l.shards[len(l.shards)-1] + 1
}

// complete reports whether the directory holds every store numShards calls
// for and none of a larger number.
func (l layout) complete(numShards int) bool {
	if numShards == 1 {
		return l.root
	}
	return l.count() == numShards && len(l.shards) == numShards
}

// unused returns the stores that numShards does not use.
func (l layout) unused(path string, numShards int) []string {
	var out []string
	if l.root && numShards > 1 {
		out = append(out, path)
	}
	for _, i := range l.shards {
		if numShards == 1 || i >= numShards {
			out = append(out, filepath.Join(path, "shard"+strconv.Itoa(i)))
		}
	}
	return out
}

// stores returns the directory of every store found.
func (l layout) stores(path string) []string {
	var out []string
	if l.root {
		out = append(out, path)
	}
	for _, i := range l.shards {
		out = append(out, filepath.Join(path, "shard"+strconv.Itoa(i)))
	}
	return out
}
