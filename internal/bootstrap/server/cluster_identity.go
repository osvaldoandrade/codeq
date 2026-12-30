package server

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/application/clusterrecord"
	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// peerCheckTimeout bounds how long a starting node waits for its peers to
// name their cluster.
const peerCheckTimeout = time.Second

// recordRetry separates two rounds of asking the members before the cluster
// record is written; zero selects the default. Tests set it to see the record
// sooner.
var recordRetry time.Duration

// raftDataFormat is the data format that a node says to the others on its Raft
// connections; zero selects the one of this build. A test sets another one to
// start a node as a build of another data format would.
var raftDataFormat uint32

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

// joinCluster reads which cluster the open stores belong to. It runs before
// Raft opens. Without Raft the record is written here: there is no other member
// to wait for.
func (rt *pebbleRuntime) joinCluster() error {
	store := pebblestore.NewClusterStore(rt.dbs[0], nil)
	state, found, err := store.Load()
	if err != nil {
		return err
	}
	id, err := clusterOfStores(state.ID, rt.dbs)
	if err != nil {
		return err
	}
	rt.member = newClusterMember(rt.cfg, id, rt.dbs, rt.logger)
	if found && rt.cfg.Raft.Enabled {
		// A directory that ran without Raft until now can hold a record its
		// new peers have never seen. The leader replicates it.
		if found, err = inGroup(rt.dbs[0]); err != nil {
			return err
		}
	}
	if found {
		rt.member.apply(state)
	}
	if !rt.cfg.Raft.Enabled {
		if err := rt.recordAlone(store); err != nil {
			return err
		}
	}
	rt.logger.Info("data directory", "path", rt.pc.Path, "numShards", rt.pc.NumShards,
		"formatVersion", datadir.FormatVersion, "clusterId", rt.member.membership.ID())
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

// recordAlone gives a node without Raft the record of its cluster.
func (rt *pebbleRuntime) recordAlone(store *pebblestore.ClusterStore) error {
	if rt.member.membership.Formed() {
		return nil
	}
	id := rt.member.membership.ID()
	if id == "" {
		id = uuid.NewString()
	}
	if err := store.Write(rt.bgCtx, id); err != nil {
		return err
	}
	rt.member.apply(clusterid.State{ID: id})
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
// data belongs to. A node without Raft is a cluster of its own.
type clusterMember struct {
	// nodeID is raft.selfId, or empty without Raft.
	nodeID     string
	membership *clusterid.Membership
	stores     []*pebblestore.DB
	logger     *slog.Logger
	// known is what this node knows about the history of the cluster.
	known atomic.Pointer[clusterHistory]
	// empty says that this node held nothing of a cluster when somebody last looked.
	empty atomic.Bool
	// stopped receives the reason when this node cannot stay in its cluster.
	stopped chan error
}

func newClusterMember(cfg *config.Config, clusterID string, stores []*pebblestore.DB, logger *slog.Logger) *clusterMember {
	m := &clusterMember{stores: stores, logger: logger, stopped: make(chan error, 1)}
	m.membership = clusterid.NewMembership(clusterID)
	m.known.Store(&clusterHistory{})
	if cfg.Raft.Enabled {
		m.nodeID = cfg.Raft.SelfID
	}
	return m
}

// report is what this node says about itself on GET /version.
func (m *clusterMember) report() clusterid.Report {
	h := m.history()
	r := clusterid.Report{
		DataFormat: datadir.FormatVersion, Formed: m.membership.Formed(),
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

// apply takes over a cluster record that is in the store: the marker of every
// shard names the cluster. It reports whether this node held the record of its
// cluster before.
func (m *clusterMember) apply(state clusterid.State) (formed bool) {
	formed = m.membership.Observe(state)
	for i, db := range m.stores {
		if err := datadir.SetCluster(db.Raw(), state.ID); err != nil {
			// The next start writes it from the record.
			m.logger.Warn("could not write the cluster ID into the marker of a store", "shard", i, "err", err)
		}
	}
	return formed
}

// guard makes the state machine of the first shard ask this member before it
// applies a cluster record. A node of another cluster applies nothing more, and
// the server stops.
func (m *clusterMember) guard() *raftpkg.KeyGuard {
	return &raftpkg.KeyGuard{
		Key: pebblestore.ClusterKey(),
		Accept: func(value []byte) error {
			state, err := clusterid.DecodeState(value)
			if err != nil {
				return err
			}
			return m.membership.Check(state)
		},
		Applied: func(value []byte) {
			state, err := clusterid.DecodeState(value)
			if err != nil {
				return // Accept has decoded the same bytes
			}
			if formed := m.apply(state); !formed {
				m.logger.Info("the cluster has its record", "clusterId", state.ID)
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

// askPeers asks the other nodes who they are. The answers have the ID of the node
// that was asked, or its URL when raft.join names it. silent has the reason for each
// one that does not answer in time: when a whole cluster starts, nobody does yet.
func (rt *pebbleRuntime) askPeers() (reports map[string]clusterid.Report, silent map[string]error) {
	ctx, cancel := context.WithTimeout(rt.bgCtx, peerCheckTimeout)
	defer cancel()
	var (
		mu    sync.Mutex
		asked sync.WaitGroup
	)
	reports, silent = map[string]clusterid.Report{}, map[string]error{}
	ask := func(peer string, question func() (clusterid.Report, error)) {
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
			ask(id, func() (clusterid.Report, error) { return rt.peers.Report(ctx, id) })
		}
	}
	for _, addr := range rt.cfg.Raft.Join {
		ask(addr, func() (clusterid.Report, error) { return rt.peers.At(ctx, addr) })
	}
	asked.Wait()
	return reports, silent
}

// checkPeers asks the peers which cluster they belong to, before Raft can
// mix this node's log with theirs. A node that has no cluster yet asks only
// the members it is to join.
func (rt *pebbleRuntime) checkPeers() (peers map[string]clusterid.Report, err error) {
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

// checkFormats keeps a node that holds nothing of a cluster from becoming a
// member next to a node whose build reads and writes another data format.
func checkFormats(peers map[string]clusterid.Report) error {
	for _, peer := range slices.Sorted(maps.Keys(peers)) {
		if theirs := peers[peer].DataFormat; theirs != datadir.FormatVersion && !peers[peer].WithoutRaft() {
			return fmt.Errorf("this node cannot be in a cluster with %s: %w", peer, &membership.FormatError{Theirs: theirs, Ours: datadir.FormatVersion})
		}
	}
	return nil
}

// checkCluster refuses to start when a peer names another cluster and none
// names this node's.
func (rt *pebbleRuntime) checkCluster(own string, peers map[string]clusterid.Report) error {
	var (
		same    bool
		foreign []*clusterid.ForeignClusterError
	)
	for _, peer := range slices.Sorted(maps.Keys(peers)) {
		switch id := peers[peer].ClusterID; id {
		case "":
		case own:
			same = true
		default:
			foreign = append(foreign, &clusterid.ForeignClusterError{Own: own, Other: id, Peer: peer})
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

// raftCluster is the cluster as the writer of its record sees it. The group of
// the first shard holds the record, and the members of every group have to
// answer.
type raftCluster struct {
	groups []*raftpkg.DB
}

// IsLeader reports whether this node may write the record.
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

// startRecordWriter writes the cluster record in the background while this
// node leads the first shard. A node without Raft has written it at startup.
func (rt *pebbleRuntime) startRecordWriter() {
	if !rt.cfg.Raft.Enabled {
		return
	}
	store := pebblestore.NewClusterStore(rt.dbs[0], rt.raftNodes[0].SetGuarded)
	writer := clusterrecord.NewWriter(rt.member.report, raftCluster{groups: rt.raftNodes}, rt.peers, store,
		clusterrecord.Options{Retry: recordRetry, Turn: rt.turn, Logger: rt.logger})
	rt.background(func(ctx context.Context) (wait func()) {
		var rounds sync.WaitGroup
		rounds.Go(func() { writer.Run(ctx) })
		return rounds.Wait
	})
}
