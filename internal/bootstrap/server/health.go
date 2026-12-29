package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	healthhttp "github.com/osvaldoandrade/codeq/internal/server/http/health"
)

// Names of the readiness checks, as GET /readyz reports them.
const (
	checkStorage     = "storage"
	checkMembership  = "membership"
	checkRaft        = "raft"
	checkReplication = "replication"
)

// errNoRaftLeader fails the Raft check for a group that knows no leader.
var errNoRaftLeader = errors.New("no leader known")

// registerHealth exposes the probes and the build version. They take no
// token, because an orchestrator has none, and return no tenant data.
// /healthz is the readiness handler under the name older probes call.
// /readyz/raft (registerRaftReadiness) keeps its own, stricter meaning.
func registerHealth(app *Application) {
	state := app.Readiness
	if state == nil {
		// An Application assembled by hand has no checks to run.
		state = readiness.New(app.Logger)
	}
	handler := healthhttp.NewHandler(state, app.version)
	app.Engine.GET("/livez", handler.Live)
	app.Engine.GET("/readyz", handler.Ready)
	app.Engine.GET("/healthz", handler.Ready)
	app.Engine.GET("/version", handler.Version)
}

// version is the body of GET /version.
func (app *Application) version() healthhttp.Version {
	v := healthhttp.Version{Info: buildinfo.Get(), Streams: app.Streams}
	if app.ClusterReport != nil {
		// An Application assembled by hand belongs to no cluster.
		v.Report = app.ClusterReport()
	}
	return v
}

// shardHealth is the part of a Pebble shard the storage check uses.
type shardHealth interface {
	Health(ctx context.Context) error
}

// newReadiness builds what GET /readyz checks: every local Pebble shard
// answers a read and, in Raft mode, this node is a member of its cluster, waits
// for nobody to go on after a loss, every local group knows a leader, and this node
// has caught up with them since it started. A node without Raft, with one shard or
// several, checks storage only.
func (rt *pebbleRuntime) newReadiness(groups []RaftGroupStatus) *readiness.State {
	shards := make([]shardHealth, len(rt.dbs))
	for i, db := range rt.dbs {
		shards[i] = db
	}
	checks := []readiness.Check{{Name: checkStorage, Run: storageCheck(shards)}}
	if rt.cfg.Raft.Enabled {
		checks = append(checks,
			// Its reasons name nodes, as GET /version does, and nothing else.
			readiness.Check{Name: checkMembership, Run: func(context.Context) error { return rt.checkServing() }, Public: true},
			readiness.Check{Name: checkRaft, Run: raftCheck(groups)},
			// Its reasons are numbers of shards and entries.
			readiness.Check{Name: checkReplication, Run: rt.catchUp.check, Public: true})
	}
	return readiness.New(rt.logger, checks...)
}

// storageCheck passes while every local Pebble shard is open and answers a
// read.
func storageCheck(shards []shardHealth) func(context.Context) error {
	return func(ctx context.Context) error {
		var failed []error
		for i, shard := range shards {
			if err := shard.Health(ctx); err != nil {
				failed = append(failed, fmt.Errorf("pebble shard %d: %w", i, err))
			}
		}
		return errors.Join(failed...)
	}
}

// raftCheck passes while every local Raft group knows a leader. A follower
// that knows its leader is ready: it serves reads, and it has a leader to
// forward writes to. A group without a leader is electing or cut off from
// its quorum, and the node can then neither accept a write nor forward it.
func raftCheck(groups []RaftGroupStatus) func(context.Context) error {
	return func(context.Context) error {
		var failed []error
		for i, group := range groups {
			if !knowsLeader(group) {
				failed = append(failed, fmt.Errorf("raft shard %d: %w", i, errNoRaftLeader))
			}
		}
		return errors.Join(failed...)
	}
}

// knowsLeader reports whether the group has a leader as this node sees it:
// the node itself or a peer. A node that has just won an election leads
// before LeaderInfo names it, so leadership is asked first.
func knowsLeader(group RaftGroupStatus) bool {
	if group.IsLeader() {
		return true
	}
	id, addr := group.LeaderInfo()
	return id != "" || addr != ""
}
