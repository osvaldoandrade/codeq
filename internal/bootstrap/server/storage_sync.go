package server

import (
	"errors"
	"fmt"
	"sync"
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
	if rt.cfg.Raft.Enabled {
		// Raft syncs by default, so the operator has turned it off.
		rt.logger.Warn("fsyncOnCommit is off in Raft mode: a node that is killed or loses its power forgets the writes since its last sync. "+
			"When that happens to a majority of the nodes at the same time, writes that the cluster has acknowledged are lost. "+
			"A node can also forget a vote it gave and vote again, so that one term has two leaders",
			"event", "codeq_raft_unsynced", "setting", "persistenceConfig.fsyncOnCommit")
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

// stopStorageSync ends the loop before the stores close. What it leaves is for
// syncStores.
func (rt *pebbleRuntime) stopStorageSync() {
	if rt.syncs != nil {
		rt.syncs.Stop()
		rt.syncs = nil
	}
}

// syncStores syncs what the stores have in memory only, all at the same time and
// whatever syncIntervalMs says. With Raft that is its log and its vote too. Of a store
// that is closed it says whether the last sync has failed.
func (rt *pebbleRuntime) syncStores() error {
	failed := make([]error, len(rt.dbs))
	var syncing sync.WaitGroup
	for shard, db := range rt.dbs {
		syncing.Go(func() {
			if err := db.Writer().SyncRest(); err != nil {
				failed[shard] = &UnsyncedStopError{Err: fmt.Errorf("the sync of shard %d has failed: %w", shard, err)}
			}
		})
	}
	syncing.Wait()
	return errors.Join(failed...)
}
