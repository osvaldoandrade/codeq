package datadir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
)

// FormatVersion is the format of the data that this build reads and writes:
// the records and keys of the stores, the replicated commands that write them,
// the layout of the directory, and what the nodes of a cluster say to each
// other. A build opens a directory with this number and refuses any other, and
// it converts nothing. The nodes of a cluster run builds with the same number.
// A change of any of these that a build with the number before would get wrong
// raises it.
const FormatVersion = 3

// markerKey holds the marker of a store. Keys under local/ belong to this
// node: a Raft snapshot copies the codeq/ range only, so neither taking nor
// installing one touches them.
var markerKey = []byte("local/marker")

// localStart and localEnd enclose the keys that belong to the node.
var localStart, localEnd = []byte("local/"), []byte("local0")

// Marker says which store of which data directory a Pebble store is, and in
// which format its data is.
type Marker struct {
	FormatVersion int `json:"formatVersion"`
	NumShards     int `json:"numShards"`
	ShardIndex    int `json:"shardIndex"`
	// ClusterID is the cluster whose data the store holds, once it has an ID.
	ClusterID string `json:"clusterId,omitempty"`
	// CreatedBy is the version of the build that marked the store.
	CreatedBy string `json:"createdBy"`
	// Restored says that the state of the store comes from a backup and that no
	// Raft log knows it yet.
	Restored *Restored `json:"restored,omitempty"`
}

// ReadMarker returns the marker of a store; found is false when it has none.
func ReadMarker(db *pebbledb.DB) (m Marker, found bool, err error) {
	value, closer, err := db.Get(markerKey)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return Marker{}, false, nil
	}
	if err != nil {
		return Marker{}, false, fmt.Errorf("read the marker of a store: %w", err)
	}
	defer func() { _ = closer.Close() }()
	if err := json.Unmarshal(value, &m); err != nil {
		return Marker{}, false, &MalformedMarkerError{Reason: err.Error()}
	}
	if m.FormatVersion < 1 {
		return Marker{}, false, &MalformedMarkerError{Reason: fmt.Sprintf("%q names no format version", value)}
	}
	return m, true, nil
}

// writeMarker syncs whatever the store's own setting is: it happens once per
// start, and a marker lost to a power failure would be written again from a
// configuration that may have changed.
func writeMarker(db *pebbledb.DB, m Marker) error {
	return m.write(func(key, value []byte) error { return db.Set(key, value, pebbledb.Sync) })
}

// write passes the key and the value of the marker to set.
func (m Marker) write(set func(key, value []byte) error) error {
	value, err := json.Marshal(m)
	if err == nil {
		err = set(markerKey, value)
	}
	if err != nil {
		return fmt.Errorf("write the marker of a store: %w", err)
	}
	return nil
}

// SetCluster records the cluster a claimed store belongs to. It is a no-op
// when the marker names that cluster already and returns a
// clusterid.ForeignClusterError when it names another.
func SetCluster(db *pebbledb.DB, id string) error {
	m, _, err := ReadMarker(db)
	switch {
	case err != nil:
		return err
	case m.ClusterID == id:
		return nil
	case m.ClusterID != "":
		return &clusterid.ForeignClusterError{Own: m.ClusterID, Other: id}
	}
	m.ClusterID = id
	return writeMarker(db, m)
}

// Directory is a data directory that is being opened with a configured
// number of shards.
type Directory struct {
	path      string
	numShards int
	createdBy string
	found     layout
}

// Open looks at the data directory path, which exists, before any of its
// stores is opened for writing. It reads the marker of every store that is
// there, without changing the store: a FormatVersionError or an
// UnmarkedStoreError leaves the directory as it was, to the byte. It returns a
// ShardCountError when the directory was created with another number of shards,
// as far as the markers tell, and an UnfinishedRestoreError when a restore into
// it has not come to its end. createdBy is the version of the running build.
func Open(path string, numShards int, createdBy string) (*Directory, error) {
	if err := checkRestore(path); err != nil {
		return nil, err
	}
	found, err := readLayout(path)
	if err != nil {
		return nil, err
	}
	d := &Directory{path: path, numShards: numShards, createdBy: createdBy, found: found}
	markers, err := found.markers(path)
	if err != nil {
		return nil, err
	}
	if found.complete(numShards) && len(d.Unused()) == 0 {
		// Exactly the stores the configuration calls for. Claim compares the
		// marker of each with the place it is in.
		return d, nil
	}
	if created := d.createdWith(markers); created != 0 && created != numShards {
		return nil, d.shardCountError(created)
	}
	return d, nil
}

// markers reads the marker of every store of the layout, by the directory of
// the store. A store that has none yet is left out.
func (l layout) markers(path string) (map[string]Marker, error) {
	markers := map[string]Marker{}
	for _, dir := range l.stores(path) {
		m, marked, err := look(dir)
		if err != nil {
			return nil, err
		}
		if marked {
			markers[dir] = m
		}
	}
	return markers, nil
}

// createdWith returns the number of shards a directory was created with whose
// stores are not exactly the ones the configuration calls for, or 0 when none
// of them has a marker. The kind of layout the configuration names is asked
// first: a complete one that holds data is in use, and stores of the other
// kind next to it are left over from an earlier change.
func (d *Directory) createdWith(markers map[string]Marker) int {
	kinds := []layout{{shards: d.found.shards}, {root: d.found.root}}
	if d.numShards == 1 {
		kinds[0], kinds[1] = kinds[1], kinds[0]
	}
	for _, kind := range kinds {
		for _, dir := range kind.stores(d.path) {
			if m, marked := markers[dir]; marked {
				return m.NumShards
			}
		}
	}
	return 0
}

// look reads the marker of a store without changing the store. It refuses
// one in another data format, and one that holds data and has no marker.
func look(dir string) (m Marker, marked bool, err error) {
	db, err := pebbledb.Open(dir, &pebbledb.Options{ReadOnly: true, FormatMajorVersion: PebbleFormat})
	if err != nil {
		return Marker{}, false, fmt.Errorf("look into the store in %s: %w", dir, err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if m, marked, err = ReadMarker(db); err != nil {
		return Marker{}, false, err
	}
	if marked {
		return m, true, m.checkFormat(dir)
	}
	return Marker{}, false, checkUnmarked(db, dir)
}

// checkUnmarked returns an UnmarkedStoreError for a store without a marker
// that holds data. A build marks a store before it writes anything else to
// it, so no build with this data format has written that data.
func checkUnmarked(db *pebbledb.DB, dir string) error {
	data, err := holdsData(db)
	if err == nil && data {
		err = &UnmarkedStoreError{Path: dir}
	}
	return err
}

// holdsData reports whether the store has any key besides the node's own.
func holdsData(db *pebbledb.DB) (bool, error) {
	it, err := db.NewIter(nil)
	if err != nil {
		return false, fmt.Errorf("look for data in a store: %w", err)
	}
	found := it.First()
	if found && bytes.HasPrefix(it.Key(), localStart) {
		found = it.SeekGE(localEnd)
	}
	if err := it.Close(); err != nil {
		return false, fmt.Errorf("look for data in a store: %w", err)
	}
	return found, nil
}

// Claim checks that an open store is shard index of this directory and has
// the data format of this build. A new store gets its marker. It returns a
// FormatVersionError for another format, and an UnmarkedStoreError for a store
// that holds data and no marker.
func (d *Directory) Claim(index int, db *pebbledb.DB) (Marker, error) {
	dir := ShardPath(d.path, d.numShards, index)
	m, found, err := ReadMarker(db)
	if err != nil {
		return Marker{}, err
	}
	if !found {
		if err := checkUnmarked(db, dir); err != nil {
			return Marker{}, err
		}
		m = Marker{FormatVersion: FormatVersion, NumShards: d.numShards, ShardIndex: index, CreatedBy: d.createdBy}
		return m, writeMarker(db, m)
	}
	if err := m.checkFormat(dir); err != nil {
		return Marker{}, err
	}
	return m, d.check(m, index)
}

func (d *Directory) check(m Marker, index int) error {
	if m.NumShards != d.numShards {
		return d.shardCountError(m.NumShards)
	}
	if m.ShardIndex != index {
		return &ShardIndexError{Path: ShardPath(d.path, d.numShards, index), Found: m.ShardIndex, Want: index}
	}
	return nil
}

// checkFormat comes before any other check: in another format the rest of
// the marker may mean something else.
func (m Marker) checkFormat(dir string) error {
	if m.FormatVersion != FormatVersion {
		return &FormatVersionError{Path: dir, Found: m.FormatVersion, CreatedBy: m.CreatedBy}
	}
	return nil
}

// Unused returns the stores of the directory that the configured number of
// shards does not use. They are left over from an earlier change of
// numShards, and the tasks in them cannot be reached.
func (d *Directory) Unused() []string { return d.found.unused(d.path, d.numShards) }

func (d *Directory) shardCountError(created int) error {
	return &ShardCountError{Path: d.path, Created: created, Configured: d.numShards}
}

// MalformedMarkerError reports a marker that cannot be read.
type MalformedMarkerError struct {
	Reason string
}

func (e *MalformedMarkerError) Error() string { return "malformed marker of a store: " + e.Reason }

// ShardCountError reports a data directory that was created with another
// number of shards than the configuration names.
type ShardCountError struct {
	Path string
	// Created is the number of shards of the directory.
	Created int
	// Configured is numShards of persistenceConfig.
	Configured int
}

func (e *ShardCountError) Error() string {
	return fmt.Sprintf("data directory %s was created with numShards %d and the configuration says %d: set numShards back to %d. "+
		"The number of shards decides where every task is stored; changing it for a directory that holds data needs an offline tool, "+
		"which codeQ does not have yet (docs/upgrading.md)", e.Path, e.Created, e.Configured, e.Created)
}

// ShardIndexError reports a store that is in the place of another shard: a
// shard directory was renamed, or a volume mounted in the wrong place.
type ShardIndexError struct {
	Path  string
	Found int
	Want  int
}

func (e *ShardIndexError) Error() string {
	return fmt.Sprintf("the store in %s is shard %d and shard %d belongs there: put each shard directory back in its place", e.Path, e.Found, e.Want)
}

// FormatVersionError reports a store whose data has another format than the
// one this build reads and writes.
type FormatVersionError struct {
	Path string
	// Found is the format version of the store.
	Found int
	// CreatedBy is the version of the build that wrote the marker.
	CreatedBy string
}

func (e *FormatVersionError) Error() string {
	return fmt.Sprintf("the store in %s has data format %d, written by codeQ %s, and this build reads and writes data format %d only. "+
		"Nothing is converted: run the release that wrote the directory, or start this build with an empty data directory (docs/upgrading.md)",
		e.Path, e.Found, e.CreatedBy, FormatVersion)
}

// UnmarkedStoreError reports a store that holds data and does not say in
// which format.
type UnmarkedStoreError struct {
	Path string
}

func (e *UnmarkedStoreError) Error() string {
	return fmt.Sprintf("the store in %s holds data and no marker that names its data format, and this build reads and writes data format %d only. "+
		"Nothing is converted: run the release that wrote the directory, or start this build with an empty data directory (docs/upgrading.md)",
		e.Path, FormatVersion)
}
