package datadir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
)

// FormatVersion is the layout of a data directory that this build writes.
const FormatVersion = 1

// markerKey holds the marker of a store. Keys under local/ belong to this
// node: a Raft snapshot copies the codeq/ range only, so neither taking nor
// installing one touches them, and releases before v0.7.0 never read them.
var markerKey = []byte("local/marker")

// localStart and localEnd enclose the keys that belong to the node.
var localStart, localEnd = []byte("local/"), []byte("local0")

// Marker says which store of which data directory a Pebble store is.
//
// A release before v0.7.0 does not know the marker: it accepts any number of
// shards and leaves the marker as it is. After such a release has run on the
// directory, the marker is a note about the past. So every start renews
// LastOpen, and a marker counts only while no other build has opened the
// store since (storeopen.Marks). One that does not count is replaced, as if
// the store had none.
type Marker struct {
	FormatVersion int `json:"formatVersion"`
	NumShards     int `json:"numShards"`
	ShardIndex    int `json:"shardIndex"`
	// ClusterID is the cluster whose data the store holds, once it has an ID.
	ClusterID string `json:"clusterId,omitempty"`
	// CreatedBy is the version of the build that first marked the store.
	CreatedBy string `json:"createdBy"`
	// LastOpen is the mark of the last open by a build that keeps the marker.
	LastOpen uint64 `json:"lastOpen"`
	// Restored says that the state of the store comes from a backup and that no
	// Raft log knows it yet. The store has RestoredFormatVersion then.
	Restored *Restored `json:"restored,omitempty"`
}

// current reports whether the marker still describes the store, given the
// mark of the last open before this one. When the opens cannot be told apart,
// it does.
func (m Marker) current(previous uint64) bool {
	return m.LastOpen == 0 || previous == 0 || m.LastOpen == previous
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
// clusterversion.ForeignClusterError when it names another.
func SetCluster(db *pebbledb.DB, id string) error {
	m, _, err := ReadMarker(db)
	switch {
	case err != nil:
		return err
	case m.ClusterID == id:
		return nil
	case m.ClusterID != "":
		return &clusterversion.ForeignClusterError{Own: m.ClusterID, Other: id}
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
	adopted   bool
	reopened  []int
}

// Open looks at the data directory path, which exists, before any of its
// stores is opened. It returns a ShardCountError when the directory was
// created with another number of shards, as far as the stores in it tell, and an
// UnfinishedRestoreError when a restore into it has not come to its end.
// createdBy is the version of the running build.
func Open(path string, numShards int, createdBy string) (*Directory, error) {
	if err := checkRestore(path); err != nil {
		return nil, err
	}
	found, err := readLayout(path)
	if err != nil {
		return nil, err
	}
	d := &Directory{path: path, numShards: numShards, createdBy: createdBy, found: found}
	if found.empty() || (found.complete(numShards) && len(d.Unused()) == 0) {
		// A new directory, or exactly the stores the configuration calls
		// for. Claim reads the marker of each once it is open.
		return d, nil
	}
	created, err := d.createdWith()
	if err != nil {
		return nil, err
	}
	if created != 0 && created != numShards {
		return nil, d.shardCountError(created)
	}
	return d, nil
}

// createdWith returns the number of shards a directory was created with whose
// stores are not exactly the ones the configuration calls for, or 0 when none
// of them holds anything. The kind of layout the configuration names is asked
// first: a complete one that holds data is in use, and stores of the other
// kind next to it are left over from an earlier change.
func (d *Directory) createdWith() (int, error) {
	kinds := []layout{{shards: d.found.shards}, {root: d.found.root}}
	if d.numShards == 1 {
		kinds[0], kinds[1] = kinds[1], kinds[0]
	}
	for _, kind := range kinds {
		created, err := kind.createdWith(d.path)
		if err != nil || created != 0 {
			return created, err
		}
	}
	return 0, nil
}

// createdWith is the number of shards the stores of one kind of layout were
// created for: what a marker says or, when they have none and hold data, what
// the layout shows. It is 0 when they are absent or empty.
func (l layout) createdWith(path string) (int, error) {
	holdsAny := false
	for _, dir := range l.stores(path) {
		m, marked, data, err := look(dir)
		if err != nil {
			return 0, err
		}
		if marked {
			return m.NumShards, nil
		}
		holdsAny = holdsAny || data
	}
	switch {
	case !holdsAny:
		return 0, nil
	case l.root:
		return 1, nil
	default:
		return l.count(), nil
	}
}

// look reads what a store says about itself without changing it. A marker
// that is no longer current is not reported.
func look(dir string) (m Marker, marked, data bool, err error) {
	last, err := storeopen.Last(dir)
	if err != nil {
		return Marker{}, false, false, fmt.Errorf("look into the store in %s: %w", dir, err)
	}
	db, err := pebbledb.Open(dir, &pebbledb.Options{ReadOnly: true, FormatMajorVersion: PebbleFormat})
	if err != nil {
		return Marker{}, false, false, fmt.Errorf("look into the store in %s: %w", dir, err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if m, marked, err = ReadMarker(db); err != nil {
		return Marker{}, false, false, err
	}
	if marked {
		if err := m.checkFormat(dir); err != nil || m.current(last) {
			return m, true, true, err
		}
	}
	data, err = holdsData(db)
	return Marker{}, false, data, err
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

// Claim checks that an open store is shard index of this directory, and
// renews its marker. A store without one gets it: the store is new, or an
// earlier release wrote it, and then it is adopted as what the configuration
// says it is. marks are those of this open of the store.
func (d *Directory) Claim(index int, db *pebbledb.DB, marks storeopen.Marks) (Marker, error) {
	m, found, err := ReadMarker(db)
	if err != nil {
		return Marker{}, err
	}
	if !found {
		return d.adopt(index, db, marks)
	}
	if err := m.checkFormat(ShardPath(d.path, d.numShards, index)); err != nil {
		return Marker{}, err
	}
	current := m.current(marks.Previous)
	if !current {
		// Open has compared the layout with the configuration. SetCluster
		// adds the cluster again, from the replicated state.
		d.reopened = append(d.reopened, index)
		m = Marker{FormatVersion: m.FormatVersion, NumShards: d.numShards, ShardIndex: index, CreatedBy: m.CreatedBy, Restored: m.Restored}
	}
	// A refused start has opened the store as well. The marker is renewed
	// before it is judged, so it still counts when the operator has put the
	// configuration right.
	m.LastOpen = marks.Current
	if err := writeMarker(db, m); err != nil {
		return Marker{}, err
	}
	return m, d.check(m, index)
}

// adopt marks a store that has no marker.
func (d *Directory) adopt(index int, db *pebbledb.DB, marks storeopen.Marks) (Marker, error) {
	data, err := holdsData(db)
	if err != nil {
		return Marker{}, err
	}
	d.adopted = d.adopted || data
	m := Marker{FormatVersion: FormatVersion, NumShards: d.numShards, ShardIndex: index, CreatedBy: d.createdBy, LastOpen: marks.Current}
	return m, writeMarker(db, m)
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

// checkFormat comes before any other check: in a newer format the rest of
// the marker may mean something else.
func (m Marker) checkFormat(dir string) error {
	if m.FormatVersion > newestFormat {
		return &FormatVersionError{Path: dir, Found: m.FormatVersion, CreatedBy: m.CreatedBy}
	}
	return nil
}

// Adopted reports whether Claim marked a store that already held data and had
// no marker.
func (d *Directory) Adopted() bool { return d.adopted }

// Reopened returns the shards that were opened since a build last renewed
// their marker: the operator went back to an earlier release and returned, or
// a start ended before it came to the marker. Claim has marked them anew.
func (d *Directory) Reopened() []int { return d.reopened }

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

// FormatVersionError reports a store written by a later release in a layout
// this build does not know.
type FormatVersionError struct {
	Path string
	// Found is the format version of the store.
	Found int
	// CreatedBy is the version of the build that wrote the marker.
	CreatedBy string
}

func (e *FormatVersionError) Error() string {
	return fmt.Sprintf("the store in %s has data format %d, written by codeQ %s, and this build knows %d at most: run a release that knows the format (docs/upgrading.md)",
		e.Path, e.Found, e.CreatedBy, newestFormat)
}
