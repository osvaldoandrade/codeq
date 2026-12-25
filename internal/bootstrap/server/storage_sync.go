package server

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// startStorageSync bounds how long an acknowledged write can stay unsynced
// when commits do not wait for the disk: one loop syncs every shard, with
// Raft's log and vote in it, while there is something to sync. It starts
// before Raft, whose first writes come with its start.
func (rt *pebbleRuntime) startStorageSync() {
	if rt.pc.FsyncOnCommit {
		return
	}
	interval := time.Duration(rt.pc.SyncIntervalMS) * time.Millisecond
	if interval <= 0 {
		rt.logger.Warn("acknowledged writes stay in the memory of the process until later ones push them out: "+
			"fsyncOnCommit is off and syncIntervalMs is 0. A process that is killed loses them, however old they are",
			"event", "codeq_storage_unsynced")
		return
	}
	writers := make([]*walsync.Writer, len(rt.dbs))
	for i, db := range rt.dbs {
		writers[i] = db.Writer()
	}
	// Both outcomes exist from the start, so an alert on errors has a zero to
	// compare with.
	for _, outcome := range []string{metrics.SyncOK, metrics.SyncError} {
		metrics.StorageSyncs.WithLabelValues(outcome)
	}
	rt.syncs = walsync.Start(interval, rt.observeSync, writers...)
}

// observeSync accounts for one sync. The process ends after a failed one,
// because it could no longer keep what it acknowledges (walsync).
func (rt *pebbleRuntime) observeSync(shard int, took time.Duration, err error) {
	metrics.StorageSyncDurationSeconds.Observe(took.Seconds())
	if err == nil {
		metrics.StorageSyncs.WithLabelValues(metrics.SyncOK).Inc()
		return
	}
	metrics.StorageSyncs.WithLabelValues(metrics.SyncError).Inc()
	rt.logger.Error("the write-ahead log cannot be synced and takes no more writes: the process stops",
		"event", "codeq_storage_sync_failed", "shard", shard, "err", err)
}

// stopStorageSync ends the loop before the stores close. Closing a store
// syncs what is left.
func (rt *pebbleRuntime) stopStorageSync() {
	if rt.syncs != nil {
		rt.syncs.Stop()
		rt.syncs = nil
	}
}
