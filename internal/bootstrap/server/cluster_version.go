package server

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/application/upgrade"
	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// peerCheckTimeout bounds how long a starting node waits for its peers to
// name their cluster.
const peerCheckTimeout = time.Second

// Tests replace these to run nodes of different builds in one process and to
// see a raise sooner.
var (
	// buildVersions returns the cluster versions the build of a node supports.
	buildVersions = clusterversion.Build
	// raiseRetry separates two rounds of asking the members; zero selects
	// the raiser's default.
	raiseRetry time.Duration
)

// openDataDirectory refuses a data directory that was created with another
// number of shards, before anything in it changes.
func (rt *pebbleRuntime) openDataDirectory() error {
	dir, err := datadir.Open(rt.pc.Path, rt.pc.NumShards, buildinfo.Get().Version)
	if err != nil {
		return err
	}
	if unused := dir.Unused(); len(unused) > 0 {
		rt.logger.Warn("the data directory holds stores that numShards does not use, left over from an earlier change of it; "+
			"the tasks in them cannot be reached",
			"path", rt.pc.Path, "numShards", rt.pc.NumShards, "unused", unused)
	}
	rt.dataDir = dir
	return nil
}

// joinCluster reads which cluster the open stores belong to and at which
// version it is, and refuses a build that cannot run there. It runs before
// Raft opens. Without Raft the version rises here to what the build supports:
// there is no other member to wait for.
func (rt *pebbleRuntime) joinCluster() error {
	rt.logDataDirectory()
	store := pebblestore.NewClusterStore(rt.dbs[0], nil)
	state, _, err := store.Load()
	if err != nil {
		return err
	}
	id, err := clusterOfStores(state.ID, rt.dbs)
	if err != nil {
		return err
	}
	rt.gate = clusterversion.NewGate(earlyFeatures(rt.cfg)...)
	rt.member = newClusterMember(rt.cfg, id, rt.gate, rt.dbs, rt.logger)
	if err := rt.member.build.Check(state.Version); err != nil {
		return fmt.Errorf("data directory %s: %w", rt.pc.Path, err)
	}
	if rt.cfg.Raft.Enabled {
		shared, err := inGroup(rt.dbs[0])
		if err != nil {
			return err
		}
		if !shared {
			// A directory that ran without Raft until now can hold a record
			// its new peers have never seen. The raiser replicates it.
			state.Version = 0
		}
	}
	if state.Version > 0 {
		rt.member.apply(state)
	}
	if !rt.cfg.Raft.Enabled {
		if err := rt.raiseAlone(store); err != nil {
			return err
		}
	}
	rt.member.logVersion()
	return nil
}

// inGroup reports whether every member of the Raft group has what is in a store. The
// state of a backup is the beginning of a group that opens after this, and every member
// it gets has the state from there.
func inGroup(db *pebblestore.DB) (in bool, err error) {
	err = db.WhileOpen(func(store *pebbledb.DB) error {
		marker, _, err := datadir.ReadMarker(store)
		if err != nil || marker.Restored != nil {
			in = err == nil
			return err
		}
		in, err = raftpkg.HasState(store)
		return err
	})
	return in, err
}

// logDataDirectory says when this start has marked a directory that an
// earlier release wrote: the first time, and again after a rollback.
func (rt *pebbleRuntime) logDataDirectory() {
	if rt.dataDir.Adopted() {
		rt.logger.Info("data directory adopted: the release that wrote it did not mark it, and it is marked now",
			"path", rt.pc.Path, "numShards", rt.pc.NumShards, "formatVersion", datadir.FormatVersion)
	}
	if shards := rt.dataDir.Reopened(); len(shards) > 0 {
		rt.logger.Info("data directory marked again: an earlier release has opened it since, or a start was interrupted",
			"path", rt.pc.Path, "numShards", rt.pc.NumShards, "shards", shards)
	}
}

// raiseAlone brings a node without Raft to the highest version it accepts.
func (rt *pebbleRuntime) raiseAlone(store *pebblestore.ClusterStore) error {
	r := rt.member.report()
	if r.Current >= r.Accepts() {
		return nil
	}
	if r.ClusterID == "" {
		r.ClusterID = uuid.NewString()
	}
	if err := store.Raise(rt.bgCtx, r.Accepts(), r.ClusterID); err != nil {
		return err
	}
	rt.member.apply(clusterversion.State{ID: r.ClusterID, Version: r.Accepts()})
	return nil
}

// clusterOfStores returns the ID of the cluster the stores belong to, from
// the cluster record and from the marker of each, or "" while none names one.
func clusterOfStores(id string, stores []*pebblestore.DB) (string, error) {
	for i, db := range stores {
		m, _, err := datadir.ReadMarker(db.Raw())
		if err != nil {
			return "", err
		}
		if id != "" && m.ClusterID != "" && m.ClusterID != id {
			return "", fmt.Errorf("the stores of the data directory belong to different clusters, shard %d to %s and the ones before it to %s", i, m.ClusterID, id)
		}
		if id == "" {
			id = m.ClusterID
		}
	}
	return id, nil
}

// clusterMember is this node as a member of its cluster: which cluster its
// data belongs to and the version that cluster is at (ADR 0024). A node
// without Raft is a cluster of its own.
type clusterMember struct {
	build clusterversion.Range
	pin   *clusterversion.Version
	// nodeID is raft.selfId, or empty without Raft.
	nodeID     string
	gate       *clusterversion.Gate
	membership *clusterversion.Membership
	stores     []*pebblestore.DB
	logger     *slog.Logger
	// known is what this node knows about the history of the cluster.
	known atomic.Pointer[clusterHistory]
	// empty says that this node held nothing of a cluster when somebody last looked.
	empty atomic.Bool
	// stopped receives the reason when this node cannot stay in its cluster.
	stopped chan error
}

func newClusterMember(cfg *config.Config, clusterID string, gate *clusterversion.Gate, stores []*pebblestore.DB, logger *slog.Logger) *clusterMember {
	m := &clusterMember{build: buildVersions(), gate: gate, stores: stores, logger: logger, stopped: make(chan error, 1)}
	m.membership = clusterversion.NewMembership(m.build, clusterID, m.gate)
	m.known.Store(&clusterHistory{})
	if cfg.Raft.MaxClusterVersion != nil {
		pin := clusterversion.Version(*cfg.Raft.MaxClusterVersion)
		m.pin = &pin
	}
	if cfg.Raft.Enabled {
		m.nodeID = cfg.Raft.SelfID
	}
	return m
}

// report is what this node says about itself on GET /version.
func (m *clusterMember) report() clusterversion.Report {
	h := m.history()
	r := clusterversion.Report{
		Min: m.build.Min, Max: m.build.Max, Current: m.gate.Version(), Pin: m.pin,
		ClusterID: m.membership.ID(), NodeID: m.nodeID, Losses: h.Losses, Stayed: h.Stayed,
	}
	if m.nodeID != "" {
		empty := m.holdsNothing()
		r.Empty = &empty
	}
	return r
}

// holdsNothing reports whether this node holds nothing of a cluster. Once it has
// something it is never empty again, so the stores are not asked any more.
func (m *clusterMember) holdsNothing() bool {
	if m.empty.Load() {
		if held, err := holdsState(m.stores); held && err == nil {
			m.empty.Store(false)
		}
	}
	return m.empty.Load()
}

// logVersion says at startup where the cluster is and whether this node lets
// it go on.
func (m *clusterMember) logVersion() {
	r := m.report()
	m.logger.Info("cluster version", "clusterVersion", r.Current, "minSupported", r.Min, "maxSupported", r.Max, "clusterId", r.ClusterID)
	switch {
	case r.Pin == nil:
	case *r.Pin < r.Current:
		m.logger.Warn("raft.maxClusterVersion is below the version the cluster has reached; a cluster version never goes down",
			"maxClusterVersion", *r.Pin, "clusterVersion", r.Current)
	case *r.Pin < r.Max:
		m.logger.Info("raft.maxClusterVersion holds the cluster version back", "maxClusterVersion", *r.Pin, "clusterVersion", r.Current)
	}
}

// apply takes over a cluster record that is in the store: the gate rises,
// and the marker of every shard names the cluster. It returns the version
// this node was at.
func (m *clusterMember) apply(state clusterversion.State) clusterversion.Version {
	from := m.membership.Observe(state)
	for i, db := range m.stores {
		if err := datadir.SetCluster(db.Raw(), state.ID); err != nil {
			// The next start writes it from the record.
			m.logger.Warn("could not write the cluster ID into the marker of a store", "shard", i, "err", err)
		}
	}
	return from
}

// guard makes the state machine of the first shard ask this member before it
// applies a cluster record. A node of another cluster, or with a build the
// cluster has moved past, applies nothing more, and the server stops.
func (m *clusterMember) guard() *raftpkg.KeyGuard {
	return &raftpkg.KeyGuard{
		Key: pebblestore.ClusterKey(),
		Accept: func(value []byte) error {
			state, err := clusterversion.DecodeState(value)
			if err != nil {
				return err
			}
			return m.membership.Check(state)
		},
		Applied: func(value []byte) {
			state, err := clusterversion.DecodeState(value)
			if err != nil {
				return // Accept has decoded the same bytes
			}
			if from := m.apply(state); from < state.Version {
				m.logger.Info("cluster version raised", "from", from, "to", state.Version,
					"enabled", featureNames(clusterversion.Between(from, state.Version)), "clusterId", state.ID)
			}
		},
		Refused: m.stop,
	}
}

// stop ends the server, because this node cannot go on in its cluster as it is.
func (m *clusterMember) stop(reason error) {
	m.logger.Error("this node cannot go on in its cluster as it is and stops", "err", reason)
	select {
	case m.stopped <- reason:
	default: // it is stopping already
	}
}

func featureNames(features []clusterversion.Feature) []string {
	names := make([]string, len(features))
	for i, f := range features {
		names[i] = f.Name()
	}
	return names
}

// earlyFeatures returns the features that do not wait for the cluster
// version on this node: the catalogs that a deprecated setting enables
// (config.Deprecations) and, without Raft, both, which such a node has always
// had.
func earlyFeatures(cfg *config.Config) []clusterversion.Feature {
	var early []clusterversion.Feature
	for _, catalog := range []struct {
		protocol string
		feature  clusterversion.Feature
	}{
		{cfg.Raft.TopicCatalogProtocol, clusterversion.TopicCatalog},
		{cfg.Raft.ScheduleCatalogProtocol, clusterversion.ScheduleCatalog},
	} {
		if strings.TrimSpace(catalog.protocol) == "v1" || !cfg.Raft.Enabled {
			early = append(early, catalog.feature)
		}
	}
	return early
}

// askPeers asks the other nodes who they are. The answers have the ID of the node
// that was asked, or its URL when raft.join names it. silent has the reason for each
// one that does not answer in time: when a whole cluster starts, nobody does yet.
func (rt *pebbleRuntime) askPeers() (reports map[string]clusterversion.Report, silent map[string]error) {
	ctx, cancel := context.WithTimeout(rt.bgCtx, peerCheckTimeout)
	defer cancel()
	var (
		mu    sync.Mutex
		asked sync.WaitGroup
	)
	reports, silent = map[string]clusterversion.Report{}, map[string]error{}
	ask := func(peer string, question func() (clusterversion.Report, error)) {
		asked.Go(func() {
			report, err := question()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				silent[peer] = err
				return
			}
			reports[peer] = report
		})
	}
	for id := range rt.directory.All() {
		if id != rt.cfg.Raft.SelfID {
			ask(id, func() (clusterversion.Report, error) { return rt.peers.Report(ctx, id) })
		}
	}
	for _, addr := range rt.cfg.Raft.Join {
		ask(addr, func() (clusterversion.Report, error) { return rt.peers.At(ctx, addr) })
	}
	asked.Wait()
	return reports, silent
}

// checkPeers asks the peers which cluster they belong to, before Raft can
// mix this node's log with theirs. A node that has no cluster yet asks only
// the members it is to join.
func (rt *pebbleRuntime) checkPeers() (peers map[string]clusterversion.Report, err error) {
	switch own := rt.member.membership.ID(); {
	case own != "":
		peers, _ = rt.askPeers()
		return peers, rt.checkCluster(own, peers)
	case len(rt.cfg.Raft.Join) > 0:
		peers, _ = rt.askPeers()
		return peers, rt.checkJoin(peers)
	default:
		return nil, nil
	}
}

// checkCluster refuses to start when a peer names another cluster and none
// names this node's.
func (rt *pebbleRuntime) checkCluster(own string, peers map[string]clusterversion.Report) error {
	var (
		same    bool
		foreign []*clusterversion.ForeignClusterError
	)
	for _, peer := range slices.Sorted(maps.Keys(peers)) {
		switch id := peers[peer].ClusterID; id {
		case "":
		case own:
			same = true
		default:
			foreign = append(foreign, &clusterversion.ForeignClusterError{Own: own, Other: id, Peer: peer})
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	if same {
		rt.logger.Error("one peer belongs to this node's cluster and another does not; stop the other one", "err", foreign[0])
		return nil
	}
	return foreign[0]
}

// raftCluster is the cluster as the raiser sees it. The group of the first
// shard holds the record, and the members of every group have to agree.
type raftCluster struct {
	groups []*raftpkg.DB
}

// IsLeader reports whether this node may raise the version.
func (c raftCluster) IsLeader() bool { return c.groups[0].IsLeader() }

// Peers returns the other members of all groups, voters or not.
func (c raftCluster) Peers() ([]string, error) {
	var peers []string
	for i, group := range c.groups {
		members, err := group.Members()
		if err != nil {
			return nil, fmt.Errorf("shard %d: %w", i, err)
		}
		for _, id := range members {
			if id != group.SelfID() && !slices.Contains(peers, id) {
				peers = append(peers, id)
			}
		}
	}
	slices.Sort(peers)
	return peers, nil
}

// startRaiser raises the cluster version in the background while this node
// leads the first shard. A node without Raft has raised it at startup.
func (rt *pebbleRuntime) startRaiser() {
	if !rt.cfg.Raft.Enabled {
		return
	}
	store := pebblestore.NewClusterStore(rt.dbs[0], rt.raftNodes[0].SetGuarded)
	raiser := upgrade.NewRaiser(rt.member.report, raftCluster{groups: rt.raftNodes}, rt.peers, store,
		upgrade.Options{Retry: raiseRetry, Turn: rt.turn, Logger: rt.logger})
	rt.background(func(ctx context.Context) (wait func()) {
		var rounds sync.WaitGroup
		rounds.Go(func() { raiser.Run(ctx) })
		return rounds.Wait
	})
}
