package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/internal/peerreport"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// testSizing keeps the stores a test opens by hand small.
func testSizing() pebblestore.Options {
	return pebblestore.Options{CacheBytes: 1 << 20, MemTableBytes: 1 << 20}
}

func persistencePath(t *testing.T, cfg *config.Config) string {
	t.Helper()
	var pc pebbleConfig
	if err := json.Unmarshal(cfg.PersistenceConfig, &pc); err != nil {
		t.Fatal(err)
	}
	return pc.Path
}

func openedDirectory(t *testing.T, path string, numShards int) *datadir.Directory {
	t.Helper()
	dir, err := datadir.Open(path, numShards, "test")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// startStores runs the startup steps up to Raft on a data directory and
// returns what they logged. The stores are closed again.
func startStores(t *testing.T, path string, numShards int, change func(*config.Config)) (string, error) {
	t.Helper()
	var log bytes.Buffer
	cfg := &config.Config{}
	if change != nil {
		change(cfg)
	}
	rt := &pebbleRuntime{
		cfg: cfg, pc: pebbleConfig{Path: path, NumShards: numShards},
		logger: slog.New(slog.NewTextHandler(&log, nil)), bgCtx: t.Context(),
	}
	if err := rt.openDataDirectory(); err != nil {
		return log.String(), err
	}
	dbs, err := openPebbleShards(rt.pc, testSizing(), rt.dataDir, cfg.Raft.Enabled)
	if err != nil {
		return log.String(), err
	}
	defer closePebbleDBs(dbs)
	rt.dbs = dbs
	err = rt.joinCluster()
	return log.String(), err
}

// editRaw changes the store of a stopped node directly.
func editRaw(t *testing.T, dir string, edit func(db *pebbledb.DB) error) {
	t.Helper()
	db, err := pebbledb.Open(dir, &pebbledb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(edit(db), db.Close()); err != nil {
		t.Fatal(err)
	}
}

// A directory that holds data and no marker is in no format that this build knows.
// The start says so and changes nothing.
func TestADirectoryWithDataAndWithoutAMarkerIsRefused(t *testing.T) {
	path := t.TempDir()
	for _, dir := range []string{"/shard0", "/shard1"} {
		editRaw(t, path+dir, func(db *pebbledb.DB) error { return db.Set([]byte("codeq/tasks/a"), []byte("{}"), pebbledb.Sync) })
	}
	for range 2 {
		_, err := startStores(t, path, 2, nil)
		var unmarked *datadir.UnmarkedStoreError
		if !errors.As(err, &unmarked) || unmarked.Path != path+"/shard0" {
			t.Fatalf("start = %v, want an UnmarkedStoreError for the first store", err)
		}
	}
}

// A directory in another data format is refused, whatever else its marker says.
func TestADirectoryInAnotherDataFormatIsRefused(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 1, nil); err != nil {
		t.Fatal(err)
	}
	editRaw(t, path, func(db *pebbledb.DB) error {
		m, _, err := datadir.ReadMarker(db)
		if err != nil {
			return err
		}
		m.FormatVersion, m.CreatedBy = 1, "0.9.0"
		value, _ := json.Marshal(m)
		return db.Set([]byte("local/marker"), value, pebbledb.Sync)
	})
	_, err := startStores(t, path, 1, nil)
	var other *datadir.FormatVersionError
	if !errors.As(err, &other) || other.Found != 1 || other.CreatedBy != "0.9.0" {
		t.Fatalf("start = %v, want a FormatVersionError for format 1", err)
	}
	want := fmt.Sprintf("data format 1, written by codeQ 0.9.0, and this build reads and writes data format %d only", datadir.FormatVersion)
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "empty data directory") {
		t.Errorf("message = %s", err)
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

// A start that refuses a data directory leaves it as it was, to the byte: no
// store is opened for writing, no reserve is written and no snapshot is removed
// before the data format of every store is known. The store has its last writes
// in its log only, as after a stop.
func TestARefusedStartLeavesTheDataDirectoryAsItWas(t *testing.T) {
	path := t.TempDir() + "/pebble"
	editRaw(t, path, func(db *pebbledb.DB) error {
		marker := []byte(`{"formatVersion":1,"numShards":1,"shardIndex":0,"createdBy":"1.0.0-rc.1","lastOpen":3}`)
		return errors.Join(
			db.Set([]byte("local/marker"), marker, pebbledb.Sync),
			db.Set([]byte("codeq/tasks/t1"), []byte(`{"id":"t1"}`), pebbledb.Sync),
		)
	})
	before := filesOf(t, path)
	for _, raft := range []bool{false, true} {
		cfg := newTopicPebbleConfig(t, path)
		if raft {
			cfg.Raft = config.RaftConfig{Enabled: true, SelfID: topicNodeOne, BindAddr: "127.0.0.1:" + pickThreeFreePorts(t)[0], Bootstrap: true}
		}
		_, err := NewApplication(cfg)
		var refused *datadir.FormatVersionError
		if !errors.As(err, &refused) || refused.Found != 1 {
			t.Fatalf("with Raft %t: the start = %v, want a FormatVersionError for format 1", raft, err)
		}
		if after := filesOf(t, path); !maps.Equal(before, after) {
			t.Fatalf("with Raft %t: the refused start changed the directory: it had the files %q and has %q",
				raft, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
		}
	}
}

// A store of the other layout that holds nothing does not keep the node from
// starting, and the log names it.
func TestAStoreThatNumShardsDoesNotUseIsReported(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 2, nil); err != nil {
		t.Fatal(err)
	}
	editRaw(t, path, func(*pebbledb.DB) error { return nil })
	log, err := startStores(t, path, 2, nil)
	if err != nil {
		t.Fatalf("the layout in use was refused: %v", err)
	}
	if !strings.Contains(log, "stores that numShards does not use") || !strings.Contains(log, "unused=["+path+"]") {
		t.Fatalf("the unused store is not reported:\n%s", log)
	}
}

// Two shards that name different clusters were put together by hand.
func TestStoresOfDifferentClustersAreRefused(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 2, nil); err != nil {
		t.Fatal(err)
	}
	editRaw(t, path+"/shard1", func(db *pebbledb.DB) error {
		m, _, err := datadir.ReadMarker(db)
		if err != nil {
			return err
		}
		m.ClusterID = "another"
		value, _ := json.Marshal(m)
		return db.Set([]byte("local/marker"), value, pebbledb.Sync)
	})
	if _, err := startStores(t, path, 2, nil); err == nil || !strings.Contains(err.Error(), "different clusters, shard 1 to another") {
		t.Fatalf("error = %v", err)
	}
}

func TestAMalformedClusterRecordStopsTheStart(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 1, nil); err != nil {
		t.Fatal(err)
	}
	editRaw(t, path, func(db *pebbledb.DB) error { return db.Set(pebblestore.ClusterKey(), []byte("{"), pebbledb.Sync) })
	var malformed *clusterid.MalformedStateError
	if _, err := startStores(t, path, 1, nil); !errors.As(err, &malformed) {
		t.Fatalf("error = %v, want a MalformedStateError", err)
	}
}

// A starting node asks its peers which cluster they are. Only an answer that
// names another cluster, with no peer in its own, keeps it from starting: a
// wrong node among the peers must not stop the right ones.
func TestAStartingNodeComparesClustersWithItsPeers(t *testing.T) {
	const own, other = "cluster-a", "cluster-b"
	peer := func(clusterID string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"dataFormatVersion":3,"clusterId":"` + clusterID + `"}`))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	cases := map[string]struct {
		own     string
		peers   map[string]string
		refused string // the peer named in the refusal
		logged  bool
	}{
		"nobody answers":             {own: own, peers: map[string]string{"node-2": down.URL, "node-3": down.URL}},
		"no peer has a cluster yet":  {own: own, peers: map[string]string{"node-2": peer(""), "node-3": down.URL}},
		"the same cluster":           {own: own, peers: map[string]string{"node-2": peer(own), "node-3": down.URL}},
		"another cluster":            {own: own, peers: map[string]string{"node-2": peer(other), "node-3": peer(other)}, refused: "node-2"},
		"the only answer is foreign": {own: own, peers: map[string]string{"node-2": down.URL, "node-3": peer(other)}, refused: "node-3"},
		"one stray among the peers":  {own: own, peers: map[string]string{"node-2": peer(own), "node-3": peer(other)}, logged: true},
		"this node has no cluster":   {own: "", peers: map[string]string{"node-2": peer(other), "node-3": peer(other)}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			// Of the two sources of an address each case uses both: node-3 has
			// a member record alone, and the others are in the setting.
			cfg := &config.Config{Raft: config.RaftConfig{Enabled: true, SelfID: "node-1", PeerHTTPAddrs: map[string]string{
				"node-1": peer(other), "node-2": tc.peers["node-2"],
			}}}
			records := map[string]membership.Member{
				"node-2": {ID: "node-2", HTTPAddr: down.URL}, "node-3": {ID: "node-3", HTTPAddr: tc.peers["node-3"]},
			}
			logger := slog.New(slog.NewTextHandler(&log, nil))
			directory := memberaddr.New(func() (map[string]membership.Member, error) { return records, nil }, cfg.Raft.PeerHTTPAddrs, logger)
			rt := &pebbleRuntime{
				cfg: cfg, logger: logger, bgCtx: t.Context(), directory: directory, peers: peerreport.New(directory.Of, nil),
				member: newClusterMember(cfg, tc.own, nil, logger),
			}
			_, err := rt.checkPeers()
			var foreign *clusterid.ForeignClusterError
			switch {
			case tc.refused == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.refused != "" && (!errors.As(err, &foreign) || foreign.Peer != tc.refused || foreign.Own != own || foreign.Other != other):
				t.Fatalf("error = %v, want a refusal that names %s", err, tc.refused)
			}
			if logged := strings.Contains(log.String(), "another does not"); logged != tc.logged {
				t.Errorf("the stray peer was logged: %t, want %t\n%s", logged, tc.logged, log.String())
			}
		})
	}
}
