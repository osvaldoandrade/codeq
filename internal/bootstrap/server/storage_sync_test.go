package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// syncRuntime is a runtime over two open shards with the loop started as pc
// says, and what it logs.
func syncRuntime(t *testing.T, pc pebbleConfig) (*pebbleRuntime, *bytes.Buffer) {
	t.Helper()
	pc.Path, pc.NumShards = t.TempDir(), 2
	var logs bytes.Buffer
	rt := &pebbleRuntime{cfg: &config.Config{}, pc: pc, logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	dbs, err := openPebbleShards(pc, pebblestore.Options{}, openedDirectory(t, pc.Path, pc.NumShards))
	if err != nil {
		t.Fatal(err)
	}
	rt.dbs = dbs
	t.Cleanup(func() { rt.closeDBs("close") })
	rt.startStorageSync()
	return rt, &logs
}

// storageSyncs returns how many syncs had the outcome, whether the series
// exists, and how many durations were observed.
func storageSyncs(t *testing.T, outcome string) (count float64, exported bool, durations uint64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			switch family.GetName() {
			case "codeq_storage_sync_total":
				if labelValue(m.GetLabel(), "outcome") == outcome {
					count, exported = m.GetCounter().GetValue(), true
				}
			case "codeq_storage_sync_duration_seconds":
				durations = m.GetHistogram().GetSampleCount()
			}
		}
	}
	return count, exported, durations
}

func TestEveryShardIsSyncedAndCounted(t *testing.T) {
	rt, logs := syncRuntime(t, pebbleConfig{SyncIntervalMS: 1})
	if _, exported, _ := storageSyncs(t, "error"); !exported {
		t.Error("no series for failed syncs before the first one; an alert on it has nothing to compare with")
	}
	syncs, _, durations := storageSyncs(t, "ok")
	for _, db := range rt.dbs {
		if err := db.Writer().Set([]byte("key"), []byte("value")); err != nil {
			t.Fatal(err)
		}
	}
	wait.Until(t, 10*time.Second, "a sync of each shard, counted", func() bool {
		now, _, observed := storageSyncs(t, "ok")
		return now >= syncs+2 && observed >= durations+2 && !rt.dbs[0].Writer().Unsynced() && !rt.dbs[1].Writer().Unsynced()
	})
	if logs.Len() > 0 {
		t.Errorf("the log has %s, want nothing", logs)
	}
}

func TestAFailedSyncIsCountedAndLogged(t *testing.T) {
	rt, logs := syncRuntime(t, pebbleConfig{SyncIntervalMS: 1})
	failed, _, durations := storageSyncs(t, "error")
	rt.observeSync(1, time.Millisecond, errors.New("no such device"))
	if now, _, observed := storageSyncs(t, "error"); now != failed+1 || observed <= durations {
		t.Errorf("%v failed syncs and %d durations, want one more than %v and %d", now, observed, failed, durations)
	}
	var line struct{ Level, Event, Err string }
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log %q: %v", logs, err)
	}
	if line.Level != "ERROR" || line.Event != "codeq_storage_sync_failed" || line.Err != "no such device" {
		t.Errorf("logged %s", logs)
	}
}

// TestAWriteDuringTheShutdownIsSynced: the streams and Raft commit after the
// other loops have ended, so the syncs go on until the stores close.
func TestAWriteDuringTheShutdownIsSynced(t *testing.T) {
	for name, stop := range map[string]func(*pebbleRuntime){
		"shutdown":                func(rt *pebbleRuntime) { _ = rt.shutdown(context.Background(), nil, nil) },
		"a start that has failed": (*pebbleRuntime).closeAfterFailure,
	} {
		t.Run(name, func(t *testing.T) {
			rt, _ := syncRuntime(t, pebbleConfig{SyncIntervalMS: 1})
			rt.limiter = ratelimit.NewInMemoryLimiter()
			synced := false
			// The spans are flushed after the loops and the streams have ended, and
			// before Raft and the stores close.
			rt.stopTracing = func(context.Context) error {
				late := rt.dbs[1].Writer()
				if err := late.Set([]byte("key"), []byte("value")); err != nil {
					t.Fatal(err)
				}
				wait.Until(t, wait.DefaultTimeout, "a sync of the late write", func() bool { return !late.Unsynced() })
				synced = true
				return nil
			}
			stop(rt)
			rt.dbs = nil // they are closed, so the cleanup has nothing to do
			if !synced {
				t.Error("nothing was written during the shutdown")
			}
			if rt.syncs != nil {
				t.Error("the syncs go on after the stores have closed")
			}
		})
	}
}

// With fsyncOnCommit there is nothing left to sync. With syncIntervalMs: 0 the
// operator turned the bound off, and hears what that means.
func TestNoLoopWithoutAUseForIt(t *testing.T) {
	durable, logs := syncRuntime(t, pebbleConfig{FsyncOnCommit: true, SyncIntervalMS: 100})
	if durable.syncs != nil || logs.Len() > 0 {
		t.Errorf("fsyncOnCommit: loop %v, log %q, want neither", durable.syncs, logs)
	}
	off, logs := syncRuntime(t, pebbleConfig{})
	if off.syncs != nil {
		t.Error("syncIntervalMs 0 started a loop")
	}
	var line struct{ Level, Event string }
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log %q: %v", logs, err)
	}
	if line.Level != "WARN" || line.Event != "codeq_storage_unsynced" {
		t.Errorf("logged %s", logs)
	}
}
