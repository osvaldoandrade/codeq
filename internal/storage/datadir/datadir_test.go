package datadir

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
)

const testBuild = "0.7.0"

// content is what a test puts into a store before the directory is opened.
type content int

const (
	none     content = iota // the store does not exist
	empty                   // created and never written
	unmarked                // holds data and no marker
	markedAs                // created by this build; the number is in the case
)

// openStore opens the store in dir the way the server does.
func openStore(t *testing.T, dir string) *storeopen.Store {
	t.Helper()
	store, err := storeopen.Open(dir, &pebbledb.Options{FormatMajorVersion: PebbleFormat})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return store
}

func closeStore(t *testing.T, store *storeopen.Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// makeStore creates the store of one shard with the given content.
func makeStore(t *testing.T, dir string, what content, numShards, index int) {
	t.Helper()
	if what == none {
		return
	}
	store := openStore(t, dir)
	defer closeStore(t, store)
	if what == empty {
		return
	}
	db := store.DB()
	if err := db.Set([]byte("codeq/tasks/t-"+strconv.Itoa(index)), []byte("{}"), pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	if what == markedAs {
		m := Marker{FormatVersion: FormatVersion, NumShards: numShards, ShardIndex: index, CreatedBy: testBuild}
		if err := writeMarker(db, m); err != nil {
			t.Fatal(err)
		}
	}
}

// start opens a directory the way the server does: every configured store,
// in order, each claimed as soon as it is open.
func start(t *testing.T, path string, numShards int) (*Directory, []Marker, error) {
	t.Helper()
	d, err := Open(path, numShards, testBuild)
	if err != nil {
		return nil, nil, err
	}
	markers := make([]Marker, 0, numShards)
	for i := range numShards {
		store := openStore(t, ShardPath(path, numShards, i))
		m, err := d.Claim(i, store.DB())
		closeStore(t, store)
		if err != nil {
			return d, nil, err
		}
		markers = append(markers, m)
	}
	return d, markers, nil
}

func TestANewDirectoryIsMarkedAndOpensAgain(t *testing.T) {
	t.Parallel()
	for _, numShards := range []int{1, 3} {
		path := t.TempDir()
		d, markers, err := start(t, path, numShards)
		if err != nil {
			t.Fatalf("%d shards: %v", numShards, err)
		}
		if len(d.Unused()) != 0 {
			t.Fatalf("%d shards: a new directory has unused stores %v", numShards, d.Unused())
		}
		for i, m := range markers {
			if want := (Marker{FormatVersion: FormatVersion, NumShards: numShards, ShardIndex: i, CreatedBy: testBuild}); m != want {
				t.Errorf("marker of shard %d = %+v, want %+v", i, m, want)
			}
		}
		again, _, err := start(t, path, numShards)
		if err != nil {
			t.Fatalf("%d shards, second start: %v, %+v", numShards, err, again)
		}
	}
}

// A build marks a store before it writes anything else to it. A store with
// data and without a marker is not of this build, in the store that is opened
// and in one that is only looked at, and it stays as it is.
func TestAStoreWithDataAndWithoutAMarkerIsRefused(t *testing.T) {
	t.Parallel()
	for _, configured := range []int{1, 2} {
		path := t.TempDir()
		makeStore(t, path, unmarked, 0, 0)
		for range 2 {
			_, _, err := start(t, path, configured)
			var refused *UnmarkedStoreError
			if !errors.As(err, &refused) || refused.Path != path {
				t.Fatalf("configured %d: error = %v, want an UnmarkedStoreError for %s", configured, err, path)
			}
			for _, want := range []string{path, "no marker", "data format " + strconv.Itoa(FormatVersion), "empty data directory"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the message does not mention %q: %s", want, err)
				}
			}
		}
	}
}

// filesOf returns the name and the bytes of every file below dir.
func filesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		files[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A refused directory is left as it was, to the byte: the marker of every store
// is read before anything is written, also when the stores are exactly the ones
// that the configuration calls for. The store of each case has its last writes in
// its log only, as after a stop, which an open for writing would turn into a table.
func TestARefusedDirectoryStaysAsItWas(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		shards int
		marker *Marker // of the last store; nil leaves it without one
		want   any
	}{
		"another data format":                    {1, &Marker{FormatVersion: 1, NumShards: 1, CreatedBy: "0.9.0"}, new(*FormatVersionError)},
		"another data format in a later store":   {3, &Marker{FormatVersion: FormatVersion + 1, NumShards: 3, ShardIndex: 2, CreatedBy: "9.9.9"}, new(*FormatVersionError)},
		"data without a marker":                  {1, nil, new(*UnmarkedStoreError)},
		"data without a marker in a later store": {3, nil, new(*UnmarkedStoreError)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := t.TempDir()
			for i := range tc.shards - 1 {
				makeStore(t, ShardPath(path, tc.shards, i), markedAs, tc.shards, i)
			}
			last := ShardPath(path, tc.shards, tc.shards-1)
			makeStore(t, last, unmarked, 0, tc.shards-1)
			if tc.marker != nil {
				store := openStore(t, last)
				if err := writeMarker(store.DB(), *tc.marker); err != nil {
					t.Fatal(err)
				}
				closeStore(t, store)
			}
			before := filesOf(t, path)
			for range 2 {
				if _, _, err := start(t, path, tc.shards); !errors.As(err, tc.want) {
					t.Fatalf("start = %v, want a %T", err, tc.want)
				}
				if after := filesOf(t, path); !maps.Equal(before, after) {
					t.Fatalf("the refused start changed the directory: it had the files %q and has %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
				}
			}
		})
	}
}

// The releases up to v1.0.0-rc.1 wrote their stores in the oldest format of
// Pebble, and this build opens a store for writing in a later one, which would
// rewrite the files of the store. Such a store is refused by its marker first,
// and it keeps its files and its Pebble format.
func TestAStoreOfAnEarlierReleaseKeepsItsPebbleFormat(t *testing.T) {
	t.Parallel()
	const earlier = pebbledb.FormatMostCompatible
	path := t.TempDir()
	db, err := pebbledb.Open(path, &pebbledb.Options{FormatMajorVersion: earlier})
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(
		db.Set([]byte("codeq/tasks/1"), []byte("{}"), pebbledb.Sync),
		writeMarker(db, Marker{FormatVersion: 1, NumShards: 1, CreatedBy: "1.0.0-rc.1"}),
		db.Close(),
	)
	if err != nil {
		t.Fatal(err)
	}
	before := filesOf(t, path)
	for range 2 {
		if _, _, err := start(t, path, 1); !errors.As(err, new(*FormatVersionError)) {
			t.Fatalf("start = %v, want a FormatVersionError", err)
		}
		if after := filesOf(t, path); !maps.Equal(before, after) {
			t.Fatalf("the refused start changed the directory: it had the files %q and has %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
		}
	}
	db, err = pebbledb.Open(path, &pebbledb.Options{FormatMajorVersion: earlier})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if got := db.FormatMajorVersion(); got != earlier {
		t.Errorf("the store has the Pebble format %d after a refused start, want %d as before", got, earlier)
	}
}

// Every way of starting with another number of shards than the directory was
// created with is refused, and nothing in the directory changes. Stores that
// hold nothing are no evidence.
func TestOpenRefusesAnotherNumberOfShards(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		root       content
		shards     []content
		marked     int // the number the markers carry
		configured int
		created    int // 0: the directory opens
	}{
		"one to four":                       {root: markedAs, marked: 1, configured: 4, created: 1},
		"four to one":                       {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 1, created: 4},
		"four to eight":                     {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 8, created: 4},
		"four to two":                       {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 2, created: 4},
		"four to two, data in the last":     {shards: []content{empty, empty, empty, markedAs}, marked: 4, configured: 2, created: 4},
		"the number is in the marker":       {shards: []content{markedAs, markedAs}, marked: 4, configured: 2, created: 4},
		"a first start that stopped midway": {shards: []content{markedAs, markedAs}, marked: 4, configured: 4},
		"empty stores of four, now two":     {shards: []content{empty, empty, empty, empty}, configured: 2},
		"empty stores of two, now one":      {shards: []content{empty, empty}, configured: 1},
		"an empty single store, now two":    {root: empty, configured: 2},
		// Stores of the other layout lie next to the ones in use, and the
		// configured layout is asked first.
		"a single store beside the shards in use": {root: markedAs, shards: []content{markedAs, markedAs}, marked: 2, configured: 2},
		"shard stores beside the store in use":    {root: markedAs, shards: []content{markedAs, markedAs}, marked: 1, configured: 1},
		// Started once by mistake with another number: that layout exists
		// and is empty, so it is not the one in use.
		"empty shards beside the store in use": {root: markedAs, shards: []content{empty, empty}, marked: 1, configured: 2, created: 1},
		"empty store beside the shards in use": {root: empty, shards: []content{markedAs, markedAs}, marked: 2, configured: 1, created: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := t.TempDir()
			makeStore(t, path, tc.root, tc.marked, 0)
			for i, what := range tc.shards {
				makeStore(t, filepath.Join(path, "shard"+strconv.Itoa(i)), what, tc.marked, i)
			}
			_, _, err := start(t, path, tc.configured)
			if tc.created == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var mismatch *ShardCountError
			if !errors.As(err, &mismatch) || mismatch.Created != tc.created || mismatch.Configured != tc.configured {
				t.Fatalf("error = %v, want created %d and configured %d", err, tc.created, tc.configured)
			}
			for _, want := range []string{"numShards " + strconv.Itoa(tc.created), "says " + strconv.Itoa(tc.configured), "offline tool", path} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the message does not mention %q: %s", want, err)
				}
			}
			// The refusal opens the directory for reading only: the right
			// number still works.
			if _, _, err := start(t, path, tc.created); err != nil {
				t.Fatalf("after the refusal, with the right number: %v", err)
			}
		})
	}
}

func TestUnusedNamesTheStoresLeftBehind(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	makeStore(t, path, markedAs, 1, 0)
	makeStore(t, filepath.Join(path, "shard0"), empty, 0, 0)
	makeStore(t, filepath.Join(path, "shard1"), empty, 0, 1)
	single, _, err := start(t, path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := single.Unused(); len(got) != 2 || got[0] != filepath.Join(path, "shard0") || got[1] != filepath.Join(path, "shard1") {
		t.Errorf("unused with one shard = %v", got)
	}

	path = t.TempDir()
	makeStore(t, path, empty, 0, 0)
	makeStore(t, filepath.Join(path, "shard0"), markedAs, 2, 0)
	makeStore(t, filepath.Join(path, "shard1"), markedAs, 2, 1)
	sharded, err := Open(path, 2, testBuild)
	if err != nil {
		t.Fatal(err)
	}
	if got := sharded.Unused(); len(got) != 1 || got[0] != path {
		t.Errorf("unused with two shards = %v", got)
	}
}

// Directories and files that only look like shards are not stores.
func TestOnlyStoresCountAsShards(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	makeStore(t, path, markedAs, 1, 0)
	for _, dir := range []string{"shard", "shard01", "shard-1", "xshard1", "shard9", "snapshots"} {
		if err := os.Mkdir(filepath.Join(path, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(path, "shard7"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(path, "shard99999999999999999999"), 0o700); err != nil {
		t.Fatal(err)
	}
	found, err := readLayout(path)
	if err != nil || !found.root || len(found.shards) != 0 {
		t.Fatalf("layout = %+v, %v; want the single store only", found, err)
	}
}

func TestOpenReportsADirectoryItCannotRead(t *testing.T) {
	t.Parallel()
	if _, err := Open(filepath.Join(t.TempDir(), "missing"), 1, testBuild); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing directory: %v", err)
	}
}

func TestClaimRefusesAShardInTheWrongPlace(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	if _, _, err := start(t, path, 2); err != nil {
		t.Fatal(err)
	}
	a, b, parked := filepath.Join(path, "shard0"), filepath.Join(path, "shard1"), filepath.Join(path, "parked")
	for _, move := range [][2]string{{a, parked}, {b, a}, {parked, b}} {
		if err := os.Rename(move[0], move[1]); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := start(t, path, 2)
	var misplaced *ShardIndexError
	if !errors.As(err, &misplaced) || misplaced.Found != 1 || misplaced.Want != 0 {
		t.Fatalf("error = %v, want shard 1 found where shard 0 belongs", err)
	}
	if !strings.Contains(err.Error(), a+" is shard 1") {
		t.Errorf("the message does not name the store: %s", err)
	}
}

// A store in another data format is refused before anything else in its
// marker is read, in the store that is opened and in one that is only looked
// at. The message names both formats and says what this build starts with.
func TestAnotherDataFormatIsRefused(t *testing.T) {
	t.Parallel()
	for _, format := range []int{1, 2, FormatVersion + 1} {
		path := t.TempDir()
		store := openStore(t, path)
		if err := writeMarker(store.DB(), Marker{FormatVersion: format, NumShards: 7, CreatedBy: "0.9.0"}); err != nil {
			t.Fatal(err)
		}
		closeStore(t, store)
		for _, configured := range []int{1, 2} {
			_, _, err := start(t, path, configured)
			var other *FormatVersionError
			if !errors.As(err, &other) || other.Found != format {
				t.Fatalf("format %d, configured %d: error = %v, want a FormatVersionError", format, configured, err)
			}
			want := fmt.Sprintf("data format %d, written by codeQ 0.9.0, and this build reads and writes data format %d only", format, FormatVersion)
			if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "empty data directory") {
				t.Errorf("message = %s", err)
			}
		}
	}
}

func TestAMalformedMarkerIsAnError(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"{", "{}"} {
		path := t.TempDir()
		store := openStore(t, path)
		if err := store.DB().Set(markerKey, []byte(value), pebbledb.Sync); err != nil {
			t.Fatal(err)
		}
		closeStore(t, store)
		for _, configured := range []int{1, 2} {
			_, _, err := start(t, path, configured)
			var malformed *MalformedMarkerError
			if !errors.As(err, &malformed) || !strings.Contains(err.Error(), "malformed marker") {
				t.Errorf("marker %q, configured %d: %v, want a MalformedMarkerError", value, configured, err)
			}
		}
	}
}

func TestSetClusterNamesTheClusterOnce(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	if _, _, err := start(t, path, 1); err != nil {
		t.Fatal(err)
	}
	store := openStore(t, path)
	defer closeStore(t, store)
	db := store.DB()
	for range 2 {
		if err := SetCluster(db, "cluster-a"); err != nil {
			t.Fatal(err)
		}
	}
	m, found, err := ReadMarker(db)
	if err != nil || !found || m.ClusterID != "cluster-a" || m.NumShards != 1 || m.CreatedBy != testBuild {
		t.Fatalf("marker = %+v, %t, %v", m, found, err)
	}
	var foreign *clusterid.ForeignClusterError
	if err := SetCluster(db, "cluster-b"); !errors.As(err, &foreign) || foreign.Own != "cluster-a" || foreign.Other != "cluster-b" {
		t.Fatalf("another cluster: %v", err)
	}
}

// A node that begins empty to join a cluster is one that joins until it is told
// otherwise, whatever arrives in its stores and however often it starts.
func TestANodeThatBeginsEmptyIsJoining(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	if _, _, err := start(t, path, 2); err != nil {
		t.Fatal(err)
	}
	var stores []*pebbledb.DB
	for i := range 2 {
		store := openStore(t, ShardPath(path, 2, i))
		defer closeStore(t, store)
		stores = append(stores, store.DB())
	}
	empty := true
	joining := func(join, want bool) {
		t.Helper()
		if got, err := Joining(stores[0], empty, join); err != nil || got != want {
			t.Fatalf("joining = %v, %v, want %v", got, err, want)
		}
	}
	joining(true, true)
	joining(false, false) // configured differently while nothing has arrived
	joining(true, true)
	if data, err := holdsData(stores[0]); err != nil || data {
		t.Fatalf("the mark counts as data: %v, %v", data, err)
	}
	empty = false // the first entry has arrived
	joining(false, true)
	joining(true, true)
	if err := Joined(stores[0]); err != nil {
		t.Fatal(err)
	}
	joining(true, false)

	// What Raft keeps are no tasks.
	for i, key := range []string{"raft/stable/CurrentTerm", "codeq/tasks/1"} {
		if err := stores[1].Set([]byte(key), []byte("x"), pebbledb.Sync); err != nil {
			t.Fatal(err)
		}
		if tasks, err := HoldsTasks(stores[1]); err != nil || tasks != (i == 1) {
			t.Errorf("a store with %s holds tasks: %v, %v", key, tasks, err)
		}
	}
	if tasks, err := HoldsTasks(stores[0]); err != nil || tasks {
		t.Errorf("a store with the mark of the node holds tasks: %v, %v", tasks, err)
	}
}

// The Pebble format is a part of the data format, so it is named here once more:
// whoever changes PebbleFormat changes this test, and FormatVersion with it. A
// store that this build creates has that format, whatever Pebble would choose by
// itself.
func TestAStoreHasThePebbleFormatOfThisBuild(t *testing.T) {
	t.Parallel()
	const want = pebbledb.FormatVirtualSSTables
	store := openStore(t, t.TempDir())
	defer closeStore(t, store)
	if got := store.DB().FormatMajorVersion(); got != want || PebbleFormat != want {
		t.Fatalf("a new store has Pebble format %d and PebbleFormat is %d, want %d for both", got, PebbleFormat, want)
	}
}
