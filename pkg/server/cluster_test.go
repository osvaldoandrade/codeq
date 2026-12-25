package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The keys a data directory keeps about its cluster: the replicated record
// and this node's marker.
const (
	clusterRecordKey = "codeq/_cluster"
	storeMarkerKey   = "local/marker"
)

// editStore changes a stopped server's store directly. The marker stays
// current, as if a build that keeps it had made the change.
func editStore(t *testing.T, path string, edit func(db *pebbledb.DB) error) {
	t.Helper()
	db, err := pebbledb.Open(path, &pebbledb.Options{FormatMajorVersion: datadir.PebbleFormat})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	opened, err := storeopen.Last(path)
	marker, _, readErr := datadir.ReadMarker(db)
	marker.LastOpen = opened
	if err := errors.Join(err, readErr, setMarker(db, marker), edit(db), db.Close()); err != nil {
		t.Fatalf("edit store: %v", err)
	}
}

func setMarker(db *pebbledb.DB, marker datadir.Marker) error {
	value, err := json.Marshal(marker)
	return errors.Join(err, db.Set([]byte(storeMarkerKey), value, pebbledb.Sync))
}

// singleVoter is testConfig for a Raft cluster of one node.
func singleVoter(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.Raft = config.RaftConfig{
		Enabled: true, SelfID: "node-1", BindAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)), Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	return cfg
}

// A node learns from the log that it is in the wrong cluster only once it
// serves. Run then stops as on a signal, closes the stores and returns why.
func TestRunStopsWhenTheNodeCannotStayInItsCluster(t *testing.T) {
	cfg := singleVoter(t)
	first := start(t, WithConfig(cfg))
	var version clusterversion.Report
	wait.Until(t, runTimeout, "the cluster version to rise", func() bool {
		_, body := first.call(t, http.MethodGet, "/version", "", "")
		return json.Unmarshal([]byte(body), &version) == nil && version.Current == version.Max && version.ClusterID != ""
	})
	if err := first.stop(t); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The directory of another cluster, as far as its marker says, with a
	// log that carries the record of this one.
	path := dataDir(t, cfg)
	editStore(t, path, func(db *pebbledb.DB) error {
		marker, _, err := datadir.ReadMarker(db)
		marker.ClusterID = "another-cluster"
		return errors.Join(err, setMarker(db, marker), db.Delete([]byte(clusterRecordKey), pebbledb.Sync))
	})
	second := start(t, WithConfig(cfg))
	err := second.wait(t)
	var foreign *clusterversion.ForeignClusterError
	if !errors.As(err, &foreign) || foreign.Own != "another-cluster" || foreign.Other != version.ClusterID {
		t.Fatalf("Run returned %v, want the two clusters", err)
	}
	if !strings.HasPrefix(err.Error(), "server stopped: ") {
		t.Errorf("message = %s", err)
	}
	if !refusesConnections(fmt.Sprintf("127.0.0.1:%d", second.port)) {
		t.Error("the port still accepts connections after Run returned")
	}
	// The stores are closed: this open would fail on their lock otherwise.
	editStore(t, path, func(*pebbledb.DB) error { return nil })
}

// The refusals that need no peer: Run returns them before it listens, and
// each says what is wrong with the directory.
func TestRunRefusesADataDirectoryItCannotServe(t *testing.T) {
	cfg := testConfig(t)
	if err := start(t, WithConfig(cfg)).stop(t); err != nil {
		t.Fatalf("Run: %v", err)
	}
	path := dataDir(t, cfg)

	resharded := *cfg
	resharded.PersistenceConfig, _ = json.Marshal(map[string]any{"path": path, "numShards": 4})
	_, err := tryStart(t, WithConfig(&resharded))
	var shards *datadir.ShardCountError
	if !errors.As(err, &shards) || shards.Created != 1 || shards.Configured != 4 {
		t.Errorf("another number of shards: %v, want a ShardCountError for 1 and 4", err)
	}

	newer := clusterversion.State{ID: "a-cluster", Version: clusterversion.Build().Max + 1}
	editStore(t, path, func(db *pebbledb.DB) error {
		return db.Set([]byte(clusterRecordKey), newer.Encode(), pebbledb.Sync)
	})
	_, err = tryStart(t, WithConfig(cfg))
	var unsupported *clusterversion.UnsupportedError
	if err == nil || errors.As(err, &unsupported) {
		t.Errorf("the record of another cluster than the marker's: %v, want a refusal that names the clusters", err)
	}
	editStore(t, path, func(db *pebbledb.DB) error {
		marker, _, err := datadir.ReadMarker(db)
		newer.ID = marker.ClusterID
		return errors.Join(err, db.Set([]byte(clusterRecordKey), newer.Encode(), pebbledb.Sync))
	})
	if _, err = tryStart(t, WithConfig(cfg)); !errors.As(err, &unsupported) || unsupported.Cluster != newer.Version {
		t.Errorf("a cluster version above the build's: %v, want an UnsupportedError", err)
	}
}
