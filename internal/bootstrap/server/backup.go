package server

import (
	"context"
	"errors"
	"io"

	pebbledb "github.com/cockroachdb/pebble"

	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
)

// startBackups returns the service that copies the stores of this node. announce
// puts a backup on record before it is sent. The stores close only after the last
// backup has ended.
func (rt *pebbleRuntime) startBackups(announce func(context.Context) error) *backupapp.Service {
	shards := make([]backupapp.Shard, len(rt.dbs))
	for i, db := range rt.dbs {
		shards[i] = backupShard{store: db, group: rt.raftNodes[i]}
	}
	build := buildinfo.Get()
	var service *backupapp.Service
	rt.background(func(ctx context.Context) (wait func()) {
		service = backupapp.NewService(ctx, backupapp.Options{
			Shards:     shards,
			CreatedBy:  archive.Build{Version: build.Version, Commit: build.Commit},
			DataFormat: datadir.FormatVersion,
			Announce:   announce,
			Everywhere: func() bool { return rt.gate.Enabled(clusterversion.ClusterBackup) },
			VolumeFull: rt.guard.Blocked,
			Logger:     rt.logger,
		})
		return service.Wait
	})
	return service
}

// backupShard is a shard as a backup sees it. group is nil without Raft.
type backupShard struct {
	store *pebblestore.DB
	group *raftpkg.DB
}

// Leader returns the node that leads the shard, as this one knows it.
func (s backupShard) Leader() (id string, here bool) {
	if s.group == nil {
		return "", true
	}
	id, _ = s.group.LeaderInfo()
	return id, s.group.IsLeader()
}

// Capture takes a view of the store. Without Raft a write is acknowledged once
// it is in the store, so the view needs nothing more.
func (s backupShard) Capture(ctx context.Context) (backupapp.View, error) {
	if s.group == nil {
		return &stateView{state: s.store.Raw().NewSnapshot()}, nil
	}
	c, err := s.group.Capture(ctx)
	if err != nil {
		return nil, err
	}
	return &stateView{state: c.State, index: c.Index, term: c.Term}, nil
}

// stateView is what a store held at one moment.
type stateView struct {
	state       *pebbledb.Snapshot
	index, term uint64
}

// Position returns the last entry of the Raft log in the state.
func (v *stateView) Position() (index, term uint64) { return v.index, v.term }

// Cluster returns the cluster record, which the first shard has.
func (v *stateView) Cluster() (clusterversion.State, error) {
	value, closer, err := v.state.Get(pebblestore.ClusterKey())
	if errors.Is(err, pebbledb.ErrNotFound) {
		return clusterversion.State{}, nil
	}
	if err != nil {
		return clusterversion.State{}, err
	}
	defer func() { _ = closer.Close() }()
	return clusterversion.DecodeState(value)
}

// Write writes the state as a stream.
func (v *stateView) Write(w io.Writer) error { return statecopy.Write(w, v.state) }

// Close lets the store drop what only the view still showed.
func (v *stateView) Close() error { return v.state.Close() }
