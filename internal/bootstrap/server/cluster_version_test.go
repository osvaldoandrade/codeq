package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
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

// What a release before v0.7.0 left is adopted by the first start, which
// says so, and only by the first.
func TestAnExistingDirectoryIsAdoptedOnceWithALogLine(t *testing.T) {
	path := t.TempDir()
	for _, dir := range []string{"/shard0", "/shard1"} {
		editRaw(t, path+dir, func(db *pebbledb.DB) error { return db.Set([]byte("codeq/tasks/a"), []byte("{}"), pebbledb.Sync) })
	}
	const line = "data directory adopted"
	first, err := startStores(t, path, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(first, line) != 1 || !strings.Contains(first, "numShards=2") || !strings.Contains(first, path) {
		t.Fatalf("want one line that says what was adopted:\n%s", first)
	}
	second, err := startStores(t, path, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second, line) {
		t.Fatalf("the second start adopted the directory again:\n%s", second)
	}
}

// Going back to an earlier release and returning shows in the log once.
func TestAReturnFromAnEarlierReleaseIsLogged(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 1, nil); err != nil {
		t.Fatal(err)
	}
	// An earlier release opens the store and does not touch the marker.
	editRaw(t, path, func(db *pebbledb.DB) error { return db.Set([]byte("codeq/tasks/a"), []byte("{}"), pebbledb.Sync) })
	const line = "data directory marked again"
	first, err := startStores(t, path, 1, nil)
	if err != nil || strings.Count(first, line) != 1 || strings.Contains(first, "adopted") {
		t.Fatalf("the return: %v, log:\n%s", err, first)
	}
	if second, err := startStores(t, path, 1, nil); err != nil || strings.Contains(second, line) {
		t.Fatalf("the start after it: %v, log:\n%s", err, second)
	}
}

func TestStoresLeftOverFromAnEarlierShardCountAreReported(t *testing.T) {
	path := t.TempDir()
	if _, err := startStores(t, path, 1, nil); err != nil {
		t.Fatal(err)
	}
	// Until v0.6.0 a node could be started with another number of shards.
	for _, dir := range []string{"/shard0", "/shard1"} {
		editRaw(t, path+dir, func(db *pebbledb.DB) error { return db.Set([]byte("codeq/tasks/a"), []byte("{}"), pebbledb.Sync) })
	}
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
		// This edit is an open of the store too; the marker stays current.
		if m.LastOpen, err = storeopen.Last(path + "/shard1"); err != nil {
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
	editRaw(t, path, func(db *pebbledb.DB) error { return db.Set(pebblestore.ClusterKey(), []byte("{"), pebbledb.Sync) })
	var malformed *clusterversion.MalformedStateError
	if _, err := startStores(t, path, 1, nil); !errors.As(err, &malformed) {
		t.Fatalf("error = %v, want a MalformedStateError", err)
	}
}

func TestThePinIsExplainedAtStartup(t *testing.T) {
	path := t.TempDir()
	log, err := startStores(t, path, 1, pinAt(0))
	if err != nil || !strings.Contains(log, "holds the cluster version back") {
		t.Fatalf("a pin at 0: %v, log:\n%s", err, log)
	}
	if log, err = startStores(t, path, 1, nil); err != nil || strings.Contains(log, "raft.maxClusterVersion") {
		t.Fatalf("no pin: %v, log:\n%s", err, log)
	}
	if log, err = startStores(t, path, 1, pinAt(0)); err != nil || !strings.Contains(log, "a cluster version never goes down") {
		t.Fatalf("a pin that comes too late: %v, log:\n%s", err, log)
	}
}

// A starting node asks its peers which cluster they are. Only an answer that
// names another cluster, with no peer in its own, keeps it from starting: a
// wrong node among the peers must not stop the right ones.
func TestAStartingNodeComparesClustersWithItsPeers(t *testing.T) {
	const own, other = "cluster-a", "cluster-b"
	peer := func(clusterID string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"maxClusterVersion":1,"clusterId":"` + clusterID + `"}`))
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
				cfg: cfg, logger: logger, bgCtx: t.Context(), directory: directory, peers: peerversion.New(directory.Of, nil),
				member: newClusterMember(cfg, tc.own, clusterversion.NewGate(), nil, logger),
			}
			_, err := rt.checkPeers()
			var foreign *clusterversion.ForeignClusterError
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
