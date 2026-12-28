package datadir

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
)

const testBuild = "0.7.0"

// content is what a test puts into a store before the directory is opened.
type content int

const (
	none     content = iota // the store does not exist
	empty                   // created and never written
	holding                 // written by a release that did not mark its stores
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
		m := Marker{FormatVersion: FormatVersion, NumShards: numShards, ShardIndex: index, CreatedBy: testBuild, LastOpen: store.Marks().Current}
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
		m, err := d.Claim(i, store.DB(), store.Marks())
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
		if d.Adopted() || len(d.Unused()) != 0 || len(d.Reopened()) != 0 {
			t.Fatalf("%d shards: a new directory counts as adopted (%t), reopened %v or has unused stores %v",
				numShards, d.Adopted(), d.Reopened(), d.Unused())
		}
		for i, m := range markers {
			if m.LastOpen == 0 {
				t.Errorf("the marker of shard %d carries no mark of this open", i)
			}
			m.LastOpen = 0
			if want := (Marker{FormatVersion: 1, NumShards: numShards, ShardIndex: i, CreatedBy: testBuild}); m != want {
				t.Errorf("marker of shard %d = %+v, want %+v", i, m, want)
			}
		}
		if again, _, err := start(t, path, numShards); err != nil || again.Adopted() || len(again.Reopened()) != 0 {
			t.Fatalf("%d shards, second start: %v, %+v", numShards, err, again)
		}
	}
}

// A directory of an earlier release has no marker. The first start adopts
// it, and only the first.
func TestADirectoryWithoutMarkersIsAdoptedOnce(t *testing.T) {
	t.Parallel()
	for _, numShards := range []int{1, 4} {
		path := t.TempDir()
		for i := range numShards {
			// Shard 2 happens to hold nothing; its neighbors do.
			what := holding
			if i == 2 {
				what = empty
			}
			makeStore(t, ShardPath(path, numShards, i), what, 0, i)
		}
		first, markers, err := start(t, path, numShards)
		if err != nil || !first.Adopted() {
			t.Fatalf("%d shards: %v, want it adopted", numShards, err)
		}
		if len(markers) != numShards || markers[numShards-1].NumShards != numShards {
			t.Fatalf("markers = %+v", markers)
		}
		second, _, err := start(t, path, numShards)
		if err != nil || second.Adopted() {
			t.Fatalf("%d shards, second start: %v, want it not adopted again", numShards, err)
		}
	}
}

// Every way of starting with another number of shards than the directory was
// created with is refused, whether or not the stores carry markers, and
// nothing in the directory changes. Stores that hold nothing are no evidence.
func TestOpenRefusesAnotherNumberOfShards(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		root       content
		shards     []content
		marked     int // the number the markers carry
		configured int
		created    int // 0: the directory opens
	}{
		"one to four, marked":               {root: markedAs, marked: 1, configured: 4, created: 1},
		"one to four, not marked":           {root: holding, configured: 4, created: 1},
		"four to one, marked":               {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 1, created: 4},
		"four to one, not marked":           {shards: []content{holding, holding, holding, holding}, configured: 1, created: 4},
		"four to eight, marked":             {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 8, created: 4},
		"four to eight, not marked":         {shards: []content{holding, holding, holding, holding}, configured: 8, created: 4},
		"four to two, marked":               {shards: []content{markedAs, markedAs, markedAs, markedAs}, marked: 4, configured: 2, created: 4},
		"four to two, not marked":           {shards: []content{holding, holding, holding, holding}, configured: 2, created: 4},
		"four to two, data in the last":     {shards: []content{empty, empty, empty, holding}, configured: 2, created: 4},
		"the number is in the marker":       {shards: []content{markedAs, markedAs}, marked: 4, configured: 2, created: 4},
		"a first start that stopped midway": {shards: []content{markedAs, markedAs}, marked: 4, configured: 4},
		"empty stores of four, now two":     {shards: []content{empty, empty, empty, empty}, configured: 2},
		"empty stores of two, now one":      {shards: []content{empty, empty}, configured: 1},
		"an empty single store, now two":    {root: empty, configured: 2},
		// An earlier change of numShards left stores behind, and the
		// configured layout is the one in use.
		"left over single store": {root: holding, shards: []content{holding, holding}, configured: 2},
		"left over shard stores": {root: holding, shards: []content{holding, holding}, configured: 1},
		// Started once by mistake with another number: that layout exists
		// and is empty, so it is not the one in use.
		"empty shards beside the store in use": {root: holding, shards: []content{empty, empty}, configured: 2, created: 1},
		"empty store beside the shards in use": {root: empty, shards: []content{holding, holding}, configured: 1, created: 2},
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

// An operator who lowered numShards under an earlier release, and has run with
// the lower number since, is refused like one who has just changed it: the two
// directories look the same. docs/upgrading.md gives the way out.
func TestALowerNumberIsAdoptedOnceTheStoresAboveItAreMovedAway(t *testing.T) {
	t.Parallel()
	path, away := t.TempDir(), t.TempDir()
	for i := range 4 {
		makeStore(t, ShardPath(path, 4, i), holding, 0, i)
	}
	var mismatch *ShardCountError
	if _, _, err := start(t, path, 2); !errors.As(err, &mismatch) {
		t.Fatalf("error = %v, want a ShardCountError", err)
	}
	for _, shard := range []string{"shard2", "shard3"} {
		if err := os.Rename(filepath.Join(path, shard), filepath.Join(away, shard)); err != nil {
			t.Fatal(err)
		}
	}
	d, markers, err := start(t, path, 2)
	if err != nil || !d.Adopted() || len(d.Unused()) != 0 || markers[1].NumShards != 2 {
		t.Fatalf("start with the two stores in use: %v, %+v, %+v", err, d, markers)
	}
}

func TestUnusedNamesTheStoresLeftBehind(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	makeStore(t, path, holding, 0, 0)
	makeStore(t, filepath.Join(path, "shard0"), holding, 0, 0)
	makeStore(t, filepath.Join(path, "shard1"), holding, 0, 1)
	single, _, err := start(t, path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := single.Unused(); len(got) != 2 || got[0] != filepath.Join(path, "shard0") || got[1] != filepath.Join(path, "shard1") {
		t.Errorf("unused with one shard = %v", got)
	}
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
	makeStore(t, path, holding, 0, 0)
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

// A store written in a later format is refused before anything else in its
// marker is read, in the store that is opened and in one that is only looked at.
func TestANewerDataFormatIsRefused(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	store := openStore(t, path)
	if err := writeMarker(store.DB(), Marker{FormatVersion: newestFormat + 1, NumShards: 7, CreatedBy: "0.9.0"}); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)
	for _, configured := range []int{1, 2} {
		_, _, err := start(t, path, configured)
		var newer *FormatVersionError
		if !errors.As(err, &newer) || newer.Found != 3 {
			t.Fatalf("configured %d: error = %v, want a FormatVersionError", configured, err)
		}
		if !strings.Contains(err.Error(), "data format 3, written by codeQ 0.9.0, and this build knows 2") {
			t.Errorf("message = %s", err)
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
	var foreign *clusterversion.ForeignClusterError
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

// A release that does not know the mark of a node that joins must not start on its
// directory, and refuses a data format that it does not know. This one starts on it,
// also after that other release has tried.
func TestANodeThatJoinsHasADataFormatOfItsOwn(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	formats := func(first int) {
		t.Helper()
		_, markers, err := start(t, path, 2)
		if err != nil {
			t.Fatal(err)
		}
		for i, format := range []int{first, FormatVersion} {
			want := Marker{FormatVersion: format, NumShards: 2, ShardIndex: i, CreatedBy: testBuild, LastOpen: markers[i].LastOpen}
			if markers[i] != want {
				t.Fatalf("the marker of store %d is %+v, want %+v", i, markers[i], want)
			}
		}
	}
	open := func(use func(db *pebbledb.DB) error) {
		t.Helper()
		store := openStore(t, ShardPath(path, 2, 0))
		defer closeStore(t, store)
		if err := use(store.DB()); err != nil {
			t.Fatal(err)
		}
	}
	formats(FormatVersion)
	open(func(db *pebbledb.DB) error { _, err := Joining(db, true, true); return err })
	formats(joiningFormatVersion)
	open(func(*pebbledb.DB) error { return nil }) // and nothing says who it was
	formats(joiningFormatVersion)
	open(Joined)
	formats(FormatVersion)
}

// earlierRelease runs a release that knows no marker on a directory: it takes
// any number of shards and writes to each of its stores.
func earlierRelease(t *testing.T, path string, numShards int) {
	t.Helper()
	for i := range numShards {
		dir := ShardPath(path, numShards, i)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := pebbledb.Open(dir, &pebbledb.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(db.Set([]byte("codeq/tasks/earlier"), []byte("{}"), pebbledb.NoSync), db.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

// An operator can go back to a release that knows no marker and return. What
// the marker says is then a note about the past, and the layout decides again,
// as for a directory that has none.
func TestAMarkerCountsOnlyWhileEveryBuildKeepsIt(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		created, between, configured int
		refused                      int // the number the refusal names; 0: the directory opens
		reopened                     []int
	}{
		"with the same number":                    {created: 3, between: 3, configured: 3, reopened: []int{0, 1, 2}},
		"with a single shard":                     {created: 1, between: 1, configured: 1, reopened: []int{0}},
		"with more shards, and this number again": {created: 2, between: 4, configured: 2, refused: 4},
		"with more shards, which stay":            {created: 2, between: 4, configured: 4, reopened: []int{0, 1}},
		"with one shard, and several again":       {created: 2, between: 1, configured: 2},
		"with one shard, which stays":             {created: 2, between: 1, configured: 1},
		"with several shards, which stay":         {created: 1, between: 2, configured: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := t.TempDir()
			if _, _, err := start(t, path, tc.created); err != nil {
				t.Fatal(err)
			}
			for i := range tc.created {
				store := openStore(t, ShardPath(path, tc.created, i))
				// The marker is current and names a cluster.
				if _, err := (&Directory{path: path, numShards: tc.created}).Claim(i, store.DB(), store.Marks()); err != nil {
					t.Fatal(err)
				}
				if err := SetCluster(store.DB(), "cluster-a"); err != nil {
					t.Fatal(err)
				}
				closeStore(t, store)
			}
			earlierRelease(t, path, tc.between)
			d, markers, err := start(t, path, tc.configured)
			if tc.refused != 0 {
				var mismatch *ShardCountError
				if !errors.As(err, &mismatch) || mismatch.Created != tc.refused {
					t.Fatalf("error = %v, want one that names %d shards", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !slices.Equal(d.Reopened(), tc.reopened) {
				t.Errorf("reopened = %v, want %v", d.Reopened(), tc.reopened)
			}
			for i, m := range markers {
				again := slices.Contains(tc.reopened, i)
				if m.NumShards != tc.configured || (again && m.ClusterID != "") {
					t.Errorf("marker of shard %d = %+v", i, m)
				}
			}
			// The chain is whole again.
			if d, _, err := start(t, path, tc.configured); err != nil || len(d.Reopened()) != 0 {
				t.Errorf("the start after that: %v, reopened %v", err, d.Reopened())
			}
		})
	}
}

// A start that refuses the directory has opened a store too. The marker must
// still count when the operator has put the number right.
func TestARefusedStartKeepsTheMarkerCurrent(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	// Two of four stores: only the marker tells this from a directory of two.
	for i := range 2 {
		makeStore(t, filepath.Join(path, "shard"+strconv.Itoa(i)), markedAs, 4, i)
	}
	for range 2 {
		var mismatch *ShardCountError
		if _, _, err := start(t, path, 2); !errors.As(err, &mismatch) || mismatch.Created != 4 {
			t.Fatalf("with two shards: %v, want a refusal that names four", err)
		}
	}
	d, _, err := start(t, path, 4)
	if err != nil || len(d.Reopened()) != 0 {
		t.Fatalf("with four shards: %v, %+v", err, d)
	}
}

// Without a mark there is nothing to compare, and the marker counts.
func TestAMarkerCountsWhenOpensCannotBeToldApart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		lastOpen, previous uint64
		want               bool
	}{{7, 7, true}, {7, 0, true}, {0, 7, true}, {7, 9, false}} {
		if got := (Marker{LastOpen: tc.lastOpen}).current(tc.previous); got != tc.want {
			t.Errorf("a marker of open %d, after open %d: current %t, want %t", tc.lastOpen, tc.previous, got, tc.want)
		}
	}
}

// PebbleFormat is what the stores of every release so far have. A change of
// this number means that the previous release cannot open the store any more,
// so it needs a cluster version (see PebbleFormat).
func TestPebbleFormatIsTheOneStoresHaveToday(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	// What releases before v0.7.0 did: they left the choice to Pebble.
	db, err := pebbledb.Open(path, &pebbledb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	before := db.FormatMajorVersion()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store := openStore(t, path)
	defer closeStore(t, store)
	if after := store.DB().FormatMajorVersion(); before != PebbleFormat || after != PebbleFormat || uint64(PebbleFormat) != 1 {
		t.Fatalf("a store had format %d, has %d after opening, and PebbleFormat is %d; want 1 everywhere", before, after, PebbleFormat)
	}
}
