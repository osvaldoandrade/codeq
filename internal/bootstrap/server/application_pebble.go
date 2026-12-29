package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/internal/memlimit"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/diskguard"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// pebbleConfig is what cfg.PersistenceConfig holds, decoded.
type pebbleConfig = config.PebbleConfig

// pebbleRuntime is the composition root for one process. Each method
// owns one setup step so no function carries the whole startup graph.
type pebbleRuntime struct {
	cfg    *config.Config
	pc     pebbleConfig
	loc    *time.Location
	logger *slog.Logger
	// webhookPolicy is the outbound policy for the URLs clients ask the
	// server to call; webhook is the client that enforces it on every
	// callback.
	webhookPolicy *webhookpolicy.Policy
	webhook       *http.Client
	opts          []ApplicationOption
	dbs           []*pebblestore.DB
	raftNodes     []*raftpkg.DB
	mux           *raftpkg.MuxAcceptor
	tls           *transportTLS
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	taskShards    []*pebblestore.TaskRepository
	resultShards  []*pebblestore.ResultRepository
	taskRepo      repository.TaskRepository
	resultRepo    repository.ResultRepository
	limiter       *ratelimit.InMemoryLimiter
	topicStore    *pebblestore.TopicStore
	queueStates   *pebblestore.QueueStateStore
	guard         *diskguard.Guard
	// workers are the open worker streams. The scheduler tells them of cancel
	// requests.
	workers *worker.Sessions
	// syncs is nil when commits sync, or nothing does.
	syncs *walsync.Loop
	// dataDir is the data directory, checked against numShards.
	dataDir *datadir.Directory
	// gate answers which features the cluster may use. Whatever writes a
	// record the previous release does not know asks it (clusterversion).
	gate *clusterversion.Gate
	// member is this node as a member of its cluster, and peers asks the
	// other members which versions they support.
	member *clusterMember
	peers  *peerversion.Client
	// directory resolves the HTTP address of every node of the cluster. It is
	// nil without Raft, as peers is.
	directory *memberaddr.Directory
	// asking is set while this node holds nothing of a cluster and does not know
	// whether it was a member of one before. joining says that it waits to be added
	// to a cluster, or is being added and does not hold the state of it yet. turn
	// keeps a change of the members and a raise of the cluster version apart.
	asking  atomic.Pointer[membership.UndecidedError]
	joining atomic.Bool
	turn    *membersapp.Turn
	// catchUp knows whether the stores of this node have what the leaders have.
	catchUp *catchUp
	// loops holds the wait of every loop that background has started.
	loops []func()
	// leaving says that this node stops. claims ends when it hands out no more tasks,
	// passedOn when it waits no longer for the claims that it has passed on, and
	// callbacks when it waits no longer for the receivers of those that are on their way.
	leaving                              atomic.Bool
	claims, passedOn, callbacks          context.Context
	endClaims, endPassedOn, endCallbacks context.CancelFunc
	// stopTracing flushes and stops the span exporter; nil until startTracing.
	stopTracing func(context.Context) error
	// pressure is used only by the storage monitor goroutine.
	pressure *memlimit.PressureMonitor
}

// newPebbleApplication constructs the Application stack on embedded Pebble.
// Rate limiting is process-local (one bucket map per process).
func newPebbleApplication(cfg *config.Config, opts ...ApplicationOption) (*Application, error) {
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("timezone: %w", err)
	}
	rt := &pebbleRuntime{
		cfg:    cfg,
		loc:    loc,
		logger: cfg.Logger(os.Stdout),
		opts:   opts,
		turn:   membersapp.NewTurn(),
	}
	warnDevelopmentShortcuts(rt.logger, cfg)
	warnAboutSettings(rt.logger, cfg)
	// The port of Raft is looked at, the policy is built and the certificates
	// are read before any store opens, so a mistake in them stops the start
	// without side effects. So does a configuration without a provider for
	// producers. An option that fails has its error when applyOptions gets to it.
	if err = checkOpenRaft(rt.logger, cfg); err != nil {
		return nil, err
	}
	given, _ := optionsOf(cfg, opts)
	if err := checkProducers(cfg, given); err != nil {
		return nil, err
	}
	policy, err := newWebhookPolicy(cfg)
	if err != nil {
		return nil, err
	}
	rt.webhookPolicy = policy
	rt.webhook = policy.HTTPClient(webhookTimeout)
	if rt.tls, err = openTLS(cfg, rt.logger); err != nil {
		return nil, err
	}
	metrics.SetMaxSeries(cfg.Metrics.OrDefaults().MaxSeries)
	pc, err := openPebbleDir(cfg)
	if err != nil {
		return nil, err
	}
	rt.pc = pc
	if err = rt.openDataDirectory(); err != nil {
		return nil, err
	}
	// The guard runs before Pebble opens so a critically full volume
	// releases its reserve and the store can open and compact.
	if err = rt.openStorageGuard(); err != nil {
		return nil, err
	}
	rt.reclaimSnapshotSpace()
	rt.dbs, err = openPebbleShards(pc, rt.pebbleSizing(), rt.dataDir, cfg.Raft.Enabled)
	if err != nil {
		return nil, err
	}
	rt.startStorageSync()
	rt.bgCtx, rt.bgCancel = context.WithCancel(context.Background())
	rt.claims, rt.endClaims = context.WithCancel(context.Background())
	rt.passedOn, rt.endPassedOn = context.WithCancel(context.Background())
	rt.callbacks, rt.endCallbacks = context.WithCancel(context.Background())
	rt.background(rt.tls.follow)
	if err = rt.joinCluster(); err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	if err = rt.openRaft(); err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	if err = rt.routeRepositories(); err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	return rt.finish()
}

// openPebbleDir decodes the persistence settings and creates the data
// directory they name.
func openPebbleDir(cfg *config.Config) (pebbleConfig, error) {
	pc, err := cfg.Pebble()
	if err != nil {
		return pebbleConfig{}, err
	}
	if err := os.MkdirAll(pc.Path, 0o700); err != nil {
		return pebbleConfig{}, fmt.Errorf("ensure pebble dir %s: %w", pc.Path, err)
	}
	return pc, nil
}

// storageStat samples the data volume; nil uses statfs. Tests replace it to
// simulate a full volume without filling the host disk.
var storageStat diskguard.StatFunc

// raftBeforeApply runs before a node applies a replicated write to its
// store; nil in production. Tests hold one node's state machine back with it,
// to have a leader that has not applied its log. It is read when the node
// opens.
var raftBeforeApply func(selfID string, index uint64)

// raftBeforeLoad runs on a node that has emptied its store and is about to fill
// it from a snapshot; nil in production. Tests hold the node there. It is read
// when the node opens.
var raftBeforeLoad func(selfID string)

// openStorageGuard builds the data-volume guard when admission is enabled
// (the config loader enables it by default). A failed startup check is
// logged, never fatal: an unknown volume must not keep the node down.
func (rt *pebbleRuntime) openStorageGuard() error {
	sc := rt.cfg.Storage
	if sc.AdmissionMaxUsedFraction <= 0 {
		return nil
	}
	var reserve int64
	if sc.ReserveBytes != nil {
		reserve = *sc.ReserveBytes
	}
	g, err := diskguard.New(diskguard.Config{
		Path:            rt.pc.Path,
		MaxUsedFraction: sc.AdmissionMaxUsedFraction,
		ReserveBytes:    reserve,
		Interval:        time.Duration(sc.CheckIntervalSeconds) * time.Second,
		Stat:            storageStat,
		Logger:          rt.logger,
	})
	if err != nil {
		return fmt.Errorf("storage guard: %w", err)
	}
	if err := g.PrepareStartup(); err != nil {
		rt.logger.Warn("storage guard startup check failed", "err", err)
	}
	rt.guard = g
	return nil
}

// pebbleSizing derives per-shard Pebble memory from the container limit.
func (rt *pebbleRuntime) pebbleSizing() pebblestore.Options {
	mc := rt.cfg.Memory
	limit, source, err := memlimit.Resolve(mc.LimitBytes, memlimit.Source{})
	if err != nil {
		rt.logger.Warn("memory limit detection failed; using legacy Pebble sizes", "err", err)
	}
	plan := memlimit.Derive(limit, rt.pc.NumShards, memlimit.Overrides{CacheBytes: mc.PebbleCacheBytes, MemTableBytes: mc.PebbleMemTableBytes})
	rt.logger.Info("pebble memory sizing",
		"limitBytes", plan.LimitBytes, "limitSource", source, "shards", rt.pc.NumShards,
		"cacheBytesPerShard", plan.CacheBytesPerShard, "memTableBytesPerShard", plan.MemTableBytesPerShard,
		"pebbleWorstCaseBytes", plan.PebbleBytes())
	rt.reportSizingFloors(plan)
	for i := range rt.pc.NumShards {
		shard := strconv.Itoa(i)
		metrics.PebbleCacheCapacityBytes.WithLabelValues(shard).Set(float64(plan.CacheBytesPerShard))
		metrics.PebbleMemTableBytes.WithLabelValues(shard).Set(float64(plan.MemTableBytesPerShard))
	}
	return pebblestore.Options{
		CacheBytes:            plan.CacheBytesPerShard,
		MemTableBytes:         plan.MemTableBytesPerShard,
		L0StopWritesThreshold: mc.PebbleL0StopWritesThreshold,
	}
}

// reportSizingFloors warns (never fails) when the container limit is too
// small for the shard count, e.g. Autopilot setting limit = a small
// request: per-shard floors then give Pebble more of the limit than the
// intended 15% + 1/32 and the Go heap has less headroom.
func (rt *pebbleRuntime) reportSizingFloors(plan memlimit.Plan) {
	metrics.MemoryPebbleMinSafeLimitBytes.Set(float64(plan.MinSafeLimitBytes))
	if !plan.FloorApplied {
		metrics.MemoryPebbleSizingFloored.Set(0)
		return
	}
	metrics.MemoryPebbleSizingFloored.Set(1)
	rt.logger.Warn("memory limit is below the safe floor for the configured Pebble shards; "+
		"per-shard cache/memtable sizes were raised to their floors. Raise the container memory "+
		"request/limit to at least minSafeLimitBytes; numShards can only be reduced with a new data directory",
		"limitBytes", plan.LimitBytes, "shards", plan.Shards, "minSafeLimitBytes", plan.MinSafeLimitBytes,
		"cacheBytesPerShard", plan.CacheBytesPerShard, "memTableBytesPerShard", plan.MemTableBytesPerShard,
		"pebbleWorstCaseBytes", plan.PebbleBytes())
}

// openPebbleShards opens the stores in order and checks the marker of each
// before it opens the next, so a directory that is refused gains no store. With
// raft set, Raft is going to run on them.
func openPebbleShards(pc pebbleConfig, sizing pebblestore.Options, dir *datadir.Directory, raft bool) ([]*pebblestore.DB, error) {
	dbs := make([]*pebblestore.DB, 0, pc.NumShards)
	for i := range pc.NumShards {
		db, err := openOnePebbleShard(pc, sizing, i)
		if err != nil {
			closePebbleDBs(dbs)
			return nil, err
		}
		dbs = append(dbs, db)
		_, err = dir.Claim(i, db.Raw(), db.OpenMarks())
		if err == nil && raft {
			err = raftpkg.KeepRecord(db.Raw(), db.OpenMarks())
		}
		if err != nil {
			closePebbleDBs(dbs)
			return nil, err
		}
	}
	return dbs, nil
}

// shardDataPath is the Pebble directory of one shard; Raft keeps its log
// in that store and its snapshots under it.
func shardDataPath(pc pebbleConfig, idx int) string {
	return datadir.ShardPath(pc.Path, pc.NumShards, idx)
}

func openOnePebbleShard(pc pebbleConfig, sizing pebblestore.Options, idx int) (*pebblestore.DB, error) {
	shardPath := shardDataPath(pc, idx)
	if pc.NumShards > 1 {
		if err := os.MkdirAll(shardPath, 0o700); err != nil {
			return nil, fmt.Errorf("ensure pebble shard dir %s: %w", shardPath, err)
		}
	}
	sizing.Path = shardPath
	sizing.FsyncOnCommit = pc.FsyncOnCommit
	db, err := pebblestore.Open(sizing)
	if err != nil {
		return nil, fmt.Errorf("open pebble shard %d: %w", idx, err)
	}
	return db, nil
}

func closePebbleDBs(dbs []*pebblestore.DB) {
	for _, db := range dbs {
		_ = db.Close()
	}
}

func (rt *pebbleRuntime) openRaft() error {
	rt.raftNodes = make([]*raftpkg.DB, len(rt.dbs))
	if !rt.cfg.Raft.Enabled {
		return rt.stayAlone()
	}
	rt.directory = memberaddr.New(pebblestore.NewMemberStore(rt.dbs[0]).All, rt.cfg.Raft.PeerHTTPAddrs, rt.logger)
	rt.peers = peerversion.New(rt.directory.Of, rt.tls.dialPeers(peerversion.DialTimeout))
	peers, err := rt.checkPeers()
	if err != nil {
		return err
	}
	if err := rt.readFirstStart(); err != nil {
		return err
	}
	retain := rt.snapshotRetain()
	metrics.RaftSnapshotRetain.Set(float64(retain))
	groups := rt.raftConfigs(retain)
	if err := rt.openHistory(groups, peers); err != nil {
		return err
	}
	mux, err := openMuxAcceptor(rt.cfg, rt.tls.raft, rt.logger)
	if err != nil {
		return err
	}
	rt.mux = mux
	for i, shardDB := range rt.dbs {
		rdb, err := rt.openRaftShard(i, shardDB, groups[i])
		if err != nil {
			return err
		}
		rt.raftNodes[i] = rdb
		rt.logStartPoint(i, rdb.StartPoint())
	}
	if rt.guard != nil {
		rt.guard.SetSnapshotSizer(rt.snapshotFootprint)
	}
	rt.warnPeersDiffer()
	advertiseAddr := ""
	if len(rt.raftNodes) > 0 && rt.raftNodes[0] != nil {
		advertiseAddr = rt.raftNodes[0].AdvertiseAddr()
	}
	rt.logger.Info("raft replication enabled",
		"selfID", rt.cfg.Raft.SelfID,
		"baseBindAddr", rt.cfg.Raft.BindAddr,
		"advertiseAddr", advertiseAddr,
		"peers", len(rt.cfg.Raft.Peers),
		"shards", len(rt.dbs),
		"tls", rt.cfg.TLS.Effective().Raft.Mode,
		"snapshotRetain", retain)
	return nil
}

// logStartPoint tells the operator whether a voter resumed from its store or
// applies its log again, which takes longer. It answers no reads meanwhile.
func (rt *pebbleRuntime) logStartPoint(shard int, at raftpkg.StartPoint) {
	switch {
	case at.BackupOf != "":
		rt.logger.Info("the state of a backup is the beginning of a new cluster", "event", "codeq_raft_formed_from_backup",
			"shard", shard, "firstIndex", at.Resumed, "clusterId", rt.member.membership.ID(), "backupOf", at.BackupOf)
	case at.Resumed != 0:
		rt.logger.Info("raft voter resumed from its store", "event", "codeq_raft_resumed",
			"shard", shard, "appliedIndex", at.Resumed, "snapshotIndex", at.Snapshot)
	case at.Replay != "":
		rt.logger.Info("raft voter applies its log again from the newest snapshot", "event", "codeq_raft_replay",
			"shard", shard, "snapshotIndex", at.Snapshot, "reason", at.Replay)
	}
}

// reclaimSnapshotSpace applies the snapshot retention to every shard before
// Pebble opens. A voter filled under an older, larger retention (or by a
// snapshot abandoned mid-write) cannot replay its WAL, so Raft would never
// run to reap those copies itself. Failures are logged, never fatal: the
// store opens exactly as before.
func (rt *pebbleRuntime) reclaimSnapshotSpace() {
	if !rt.cfg.Raft.Enabled {
		return
	}
	retain := rt.snapshotRetain()
	for i := range rt.pc.NumShards {
		got, err := raftpkg.ReclaimSnapshotsBeforeOpen(shardDataPath(rt.pc, i), retain)
		if err != nil {
			rt.logger.Warn("raft snapshot reclaim before open failed", "shard", i, "retain", retain, "err", err)
		}
		if got.FreedBytes > 0 || got.Abandoned > 0 {
			rt.logger.Info("raft snapshot space reclaimed before open", "shard", i, "retain", retain,
				"abandoned", got.Abandoned, "freedBytes", got.FreedBytes, "retainedBytes", got.RetainedBytes)
		}
	}
	if rt.guard != nil {
		if _, err := rt.guard.Refresh(); err != nil {
			rt.logger.Warn("storage guard refresh after snapshot reclaim failed", "err", err)
		}
	}
}

// snapshotRetain resolves raft.snapshotRetain. An explicit value wins;
// 0 (auto, the loader default) keeps one snapshot on data volumes of at
// most 1 GiB and two otherwise or when the volume size is unknown.
func (rt *pebbleRuntime) snapshotRetain() int {
	if rt.cfg.Raft.SnapshotRetain > 0 {
		return rt.cfg.Raft.SnapshotRetain
	}
	stat := storageStat
	if stat == nil {
		stat = diskguard.Statfs
	}
	u, err := stat(rt.pc.Path)
	if err != nil || !u.Known() {
		rt.logger.Warn("data volume size unknown; using the default raft snapshot retention",
			"retain", raftpkg.DefaultSnapshotRetain, "err", err)
		return raftpkg.DefaultSnapshotRetain
	}
	return raftpkg.AutoSnapshotRetain(u.TotalBytes)
}

// snapshotFootprint sums every shard's Raft snapshot space for the data
// volume guard. The next snapshot is estimated as the larger of the newest
// snapshot on disk and the live replicated state, so a growing queue is
// covered before its next snapshot. It runs on the monitor goroutine only.
func (rt *pebbleRuntime) snapshotFootprint() (diskguard.SnapshotFootprint, error) {
	var (
		fp   diskguard.SnapshotFootprint
		errs []error
	)
	for _, node := range rt.raftNodes {
		if node == nil {
			continue
		}
		fp.Retain = node.SnapshotRetain()
		du, err := node.SnapshotDiskUsage()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		live, err := node.LiveStateBytes()
		if err != nil {
			errs = append(errs, err)
		}
		fp.EstimateBytes += max(du.LatestBytes, live)
		fp.OnDiskBytes += du.OnDiskBytes
	}
	return fp, errors.Join(errs...)
}

func openMuxAcceptor(cfg *config.Config, security *raftpkg.Security, logger *slog.Logger) (*raftpkg.MuxAcceptor, error) {
	if !cfg.Raft.MuxEnabled {
		return nil, nil
	}
	acc, err := raftpkg.NewMuxAcceptorAdvertising(cfg.Raft.BindAddr, muxAdvertiseAddr(cfg), security, logger)
	if err != nil {
		return nil, fmt.Errorf("raft mux acceptor: %w", err)
	}
	return acc, nil
}

// raftConfigs returns the settings of every shard's Raft group, without those of
// its transport.
func (rt *pebbleRuntime) raftConfigs(snapshotRetain int) []raftpkg.Config {
	groups := make([]raftpkg.Config, len(rt.dbs))
	for i, shardDB := range rt.dbs {
		raftCfg := raftSettings(rt.cfg)
		raftCfg.Logger = rt.logger.With("shard", i)
		raftCfg.Path = shardDataPath(rt.pc, i)
		raftCfg.HTTPAddr = rt.directory.Of
		// Resolved by snapshotRetain; zero selects the raft package default (2).
		raftCfg.SnapshotRetain = snapshotRetain
		raftCfg.StoreMarks = shardDB.OpenMarks()
		raftCfg.Applied = shardDB.NoteApplied
		if hook := raftBeforeApply; hook != nil {
			raftCfg.BeforeApply = func(index uint64) { hook(rt.cfg.Raft.SelfID, index) }
		}
		if hook := raftBeforeLoad; hook != nil {
			raftCfg.BeforeLoad = func() { hook(rt.cfg.Raft.SelfID) }
		}
		groups[i] = raftCfg
	}
	// The cluster record lives in the first shard.
	groups[0].Guard = rt.member.guard()
	return groups
}

func (rt *pebbleRuntime) openRaftShard(idx int, shardDB *pebblestore.DB, raftCfg raftpkg.Config) (*raftpkg.DB, error) {
	raftCfg.Security = rt.tls.raft
	if err := applyShardTransport(rt.cfg, rt.mux, idx, &raftCfg); err != nil {
		return nil, err
	}
	rdb, err := raftpkg.OpenWithPebble(rt.bgCtx, raftCfg, shardDB.Writer())
	if err != nil {
		return nil, fmt.Errorf("raft open shard %d: %w", idx, err)
	}
	shardDB.AttachReplicator(rdb)
	return rdb, nil
}

// raftSettings are the settings every shard's Raft group shares.
func raftSettings(cfg *config.Config) raftpkg.Config {
	return raftpkg.Config{
		SelfID:        cfg.Raft.SelfID,
		Bootstrap:     cfg.Raft.Bootstrap,
		HeartbeatMS:   cfg.Raft.HeartbeatMS,
		ElectionMS:    cfg.Raft.ElectionMS,
		LeaderLeaseMS: cfg.Raft.LeaderLeaseMS,
		CommitMS:      cfg.Raft.CommitMS,
		ApplyTimeout:  time.Duration(cfg.Raft.ApplyTimeoutSeconds) * time.Second,
		// Zero or less selects the raft package default (2048).
		TrailingLogs: uint64(max(cfg.Raft.TrailingLogs, 0)), // #nosec G115 -- clamped non-negative
	}
}

func applyShardTransport(cfg *config.Config, mux *raftpkg.MuxAcceptor, idx int, raftCfg *raftpkg.Config) error {
	if mux != nil {
		return applyMuxShard(cfg, mux, idx, raftCfg)
	}
	return applyOffsetShard(cfg, idx, raftCfg)
}

func applyMuxShard(cfg *config.Config, mux *raftpkg.MuxAcceptor, idx int, raftCfg *raftpkg.Config) error {
	// Shard index is a configured count, not an untrusted integer.
	sl, err := mux.RegisterGroup(uint32(idx)) // #nosec G115 -- idx is a small non-negative shard number
	if err != nil {
		return fmt.Errorf("raft mux register shard %d: %w", idx, err)
	}
	raftCfg.StreamLayer = sl
	raftCfg.BindAddr = mux.Addr().String()
	raftCfg.PeerAddrs = cfg.Raft.Peers
	raftCfg.PeerDialAddrs = cfg.Raft.PeerDialAddrs
	return nil
}

func applyOffsetShard(cfg *config.Config, idx int, raftCfg *raftpkg.Config) error {
	addr, err := bindAddrForShard(cfg.Raft.BindAddr, idx)
	if err != nil {
		return fmt.Errorf("raft bind addr shard %d: %w", idx, err)
	}
	peers, err := peersForShard(cfg.Raft.Peers, idx)
	if err != nil {
		return fmt.Errorf("raft peers shard %d: %w", idx, err)
	}
	// A shard's listener is its peer's base port plus the shard index, so
	// the address this node dials for it moves by the same offset.
	dial, err := peersForShard(cfg.Raft.PeerDialAddrs, idx)
	if err != nil {
		return fmt.Errorf("raft peer dial addrs shard %d: %w", idx, err)
	}
	raftCfg.BindAddr = addr
	raftCfg.PeerAddrs = peers
	raftCfg.PeerDialAddrs = dial
	return nil
}

func (rt *pebbleRuntime) routeRepositories() error {
	rt.topicStore = pebblestore.NewTopicStore(rt.dbs[0], rt.dbs[1:]...)
	rt.topicStore.SetLimits(declaredLimits(rt.cfg))
	queueStates, err := pebblestore.OpenQueueStateStore(rt.dbs[0], rt.dbs[1:]...)
	if err != nil {
		return err
	}
	rt.queueStates = queueStates
	declared := declaredLimits(rt.cfg)
	inFlight := pebblestore.NewInFlight(declared.TenantMaxInFlight)
	waiting := pebblestore.NewWaitingTasks(declared)
	for i, db := range rt.dbs {
		db.CountWaitingIn(waiting)
		db.SetTopicPolicyReader(rt.topicStore)
		db.SetPolicyDefaults(policyDefaults(rt.cfg))
		db.SetFinishedIndex(func() error { return rt.gate.Require(clusterversion.FinishedIndex) })
		db.ShareInFlight(inFlight)
		db.SetDispatchLimits(func() bool { return rt.gate.Enabled(clusterversion.DispatchLimits) })
		db.SetPolicyEnforcement(func() bool { return rt.gate.Enabled(clusterversion.QueuePolicy) })
		db.SetCallbackOutbox(func() bool { return rt.gate.Enabled(clusterversion.CallbackOutbox) })
		if rt.guard != nil {
			db.SetCreateAdmission(rt.guard.AdmitCreate)
		}
		if err := db.SetAbsoluteExpiryCapacity(rt.cfg.AbsoluteIdentityBudget, strconv.Itoa(i)); err != nil {
			return err
		}
	}
	rt.taskShards = make([]*pebblestore.TaskRepository, len(rt.dbs))
	rt.resultShards = make([]*pebblestore.ResultRepository, len(rt.dbs))
	for i, db := range rt.dbs {
		taskShard, err := pebblestore.OpenTaskRepository(db, rt.loc, rt.cfg.BackoffPolicy, rt.cfg.BackoffBaseSeconds, rt.cfg.BackoffMaxSeconds)
		if err != nil {
			return fmt.Errorf("shard %d: %w", i, err)
		}
		rt.taskShards[i] = taskShard
		rt.resultShards[i] = pebblestore.NewResultRepository(db, rt.loc)
	}
	rt.taskRepo = rt.taskShards[0]
	rt.resultRepo = rt.resultShards[0]
	if rt.pc.NumShards > 1 {
		shardedTasks, err := pebblestore.NewShardedTaskRepository(rt.taskShards)
		if err != nil {
			return err
		}
		shardedResults, err := pebblestore.NewShardedResultRepository(rt.resultShards)
		if err != nil {
			return err
		}
		rt.taskRepo, rt.resultRepo = shardedTasks, shardedResults
		rt.logger.Info("pebble shards enabled", "shards", rt.pc.NumShards)
	}
	return nil
}

// policyDefaults is the policy of a queue without a topic.
func policyDefaults(cfg *config.Config) queuetopic.Policy {
	return queuetopic.Policy{
		MaxAttempts:         cfg.MaxAttemptsDefault,
		RetentionSeconds:    queuetopic.DefaultRetentionSeconds,
		DLQRetentionSeconds: queuetopic.DefaultDLQRetentionSeconds,
	}
}

func (rt *pebbleRuntime) finish() (*Application, error) {
	rt.limiter = ratelimit.NewInMemoryLimiter()
	rt.workers = worker.NewSessions()
	rt.workers.Busy = (&leaseHolders{rt: rt}).has
	rt.startTracing()
	callback := rt.newResultCallback()
	rt.startReapers(callback)
	rt.sweepWorkerSubscriptions()
	scheduler := services.NewSchedulerService(
		rt.taskRepo, callback, rt.loc, time.Now,
		rt.cfg.DefaultLeaseSeconds, rt.cfg.RequeueInspectLimit, rt.cfg.MaxAttemptsDefault,
		rt.cfg.BackoffPolicy, rt.cfg.BackoffBaseSeconds, rt.cfg.BackoffMaxSeconds,
		services.WithWebhookPolicy(rt.webhookPolicy),
		services.WithLimits(declaredLimits(rt.cfg)),
		services.WithMaxDeferralsDefault(rt.cfg.MaxDeferralsDefault),
		services.WithCancellation(func() error { return rt.gate.Require(clusterversion.Cancellation) }),
		services.WithCancelNotice(rt.workers.CancelTask),
		services.WithConcurrencyKeys(func() error { return rt.gate.Require(clusterversion.ConcurrencyKeys) }),
		services.WithClaimsUntil(rt.claims),
	)
	results := services.NewResultsService(rt.resultRepo, callback, rt.logger, time.Now, rt.loc)
	app := rt.newApplication(rt.httpEngine(), scheduler, results)
	app.Messages = topicsapp.NewPublisher(pebblestore.NewPublisher(rt.topicStore, rt.taskShards...), rt.webhookPolicy,
		declaredLimits(rt.cfg), rt.subscriptionsAvailable, time.Now)
	app.Schedules = rt.startSchedules(callback)
	app.Callbacks = rt.startCallbacks()
	app.Queues = rt.newQueueService()
	app.downloads, app.endDownloads = context.WithCancel(rt.bgCtx)
	app.Backups = rt.startBackups(app.downloads, app.Audit.Announce)
	if err := rt.applyOptions(app); err != nil {
		return nil, err
	}
	if err := installValidators(app, rt.cfg); err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	return rt.openStreams(app, scheduler, results)
}

// startTracing installs the trace-context propagator and, when tracing is
// enabled, the span exporter. It runs before any service that propagates or
// records trace context is built. Setup fails open, so a collector that is
// down never stops the server from starting.
func (rt *pebbleRuntime) startTracing() {
	stop, err := tracing.Setup(context.Background(), tracing.Config{
		Enabled:      rt.cfg.TracingEnabled,
		ServiceName:  rt.cfg.TracingServiceName,
		OTLPEndpoint: rt.cfg.TracingOtlpEndpoint,
		OTLPInsecure: rt.cfg.TracingOtlpInsecure,
		SampleRatio:  rt.cfg.TracingSampleRatio,
	}, rt.logger)
	if err != nil {
		rt.logger.Warn("tracing setup failed; continuing without tracing", "err", err)
		return
	}
	rt.stopTracing = stop
}

// flushTracing exports the spans still buffered. It runs once the servers
// have stopped, so the spans of the last requests are included.
func (rt *pebbleRuntime) flushTracing(ctx context.Context) {
	if rt.stopTracing == nil {
		return
	}
	if err := rt.stopTracing(ctx); err != nil {
		rt.logger.Warn("tracing shutdown", "err", err)
	}
	rt.stopTracing = nil
}

func (rt *pebbleRuntime) newResultCallback() services.ResultCallbackService {
	return services.NewResultCallbackService(
		rt.logger, rt.cfg.WebhookHmacSecret, rt.cfg.ResultWebhookMaxAttempts,
		rt.cfg.ResultWebhookBaseBackoffSeconds, rt.cfg.ResultWebhookMaxBackoffSeconds,
		rt.limiter, ratelimit.Bucket(rt.cfg.RateLimit.Webhook), rt.webhook,
	)
}

// sweepWorkerSubscriptions removes what the worker subscriptions of earlier
// releases have stored. It waits for the cluster version of v0.9.0, because a
// node of v0.8.0 still works with those records.
func (rt *pebbleRuntime) sweepWorkerSubscriptions() {
	enabled := func() bool { return rt.gate.Enabled(clusterversion.WorkerSubSweep) }
	rt.background(pebblestore.NewWorkerSubscriptionSweep(rt.dbs[0], rt.logger, enabled).Start)
}

// newQueueService builds the service that pauses, resumes and purges queues. It
// waits for the cluster version that introduces the record of a paused queue
// (ADR 0020): a leader of an older release ignores the record and goes on
// handing out the tasks.
func (rt *pebbleRuntime) newQueueService() *queuesapp.Service {
	available := func() error { return rt.gate.Require(clusterversion.QueueState) }
	return queuesapp.NewService(rt.queueStates, rt.taskRepo, available, rt.logger, time.Now)
}

// reaperOptions returns what the reapers of all shards have in common.
func (rt *pebbleRuntime) reaperOptions(callback services.ResultCallbackService) pebblestore.ReaperOptions {
	return pebblestore.ReaperOptions{
		BackoffPolicy:      rt.cfg.BackoffPolicy,
		BackoffBaseSeconds: rt.cfg.BackoffBaseSeconds,
		BackoffMaxSeconds:  rt.cfg.BackoffMaxSeconds,
		MaxAttemptsDefault: rt.cfg.MaxAttemptsDefault,
		AuditRetention:     time.Duration(rt.cfg.Audit.OrDefaults().RetentionSeconds) * time.Second,
		DLQCallback: func(ctx context.Context, task domain.Task, rec domain.ResultRecord) {
			if callback != nil {
				callback.Send(ctx, task, rec)
			}
		},
	}
}

func (rt *pebbleRuntime) startReapers(callback services.ResultCallbackService) {
	opts := rt.reaperOptions(callback)
	for i, shardDB := range rt.dbs {
		shardOpts := opts
		repo := rt.taskShards[i]
		shardOpts.OnDelayed = repo.NoteDelayed
		repo.SetDeadLetterCallback(opts.DLQCallback)
		if rt.cfg.Raft.Enabled && rt.raftNodes[i] != nil {
			ref := rt.raftNodes[i]
			shardOpts.LeaderGate = ref.IsLeader
			// Sweep only after the leader's barrier and dispatch rebuild
			// (ADR 0015), never on a state older than the committed log.
			shardOpts.LeaderReady = repo.EnsureLeaderDispatch
		}
		rt.background(pebblestore.NewReaper(shardDB, rt.loc, rt.logger, shardOpts).Start)
	}
}

// startSchedules wires the recurring schedule catalog on the first shard
// and starts the runner gated on that shard's leadership (ADR 0006). Both
// wait for the cluster version that introduces the replicated catalog, and
// what schedules gained in v0.7.0 waits for its own.
// Scheduled tasks are created on the first shard too, so the runner never
// depends on the leaders of the other shards.
func (rt *pebbleRuntime) startSchedules(callback services.ResultCallbackService) *schedulesapp.Service {
	store := pebblestore.NewScheduleStore(rt.dbs[0])
	store.SetLimits(declaredLimits(rt.cfg))
	var tasks repository.TaskRepository = rt.taskShards[0]
	if sharded, ok := rt.taskRepo.(*pebblestore.ShardedTaskRepository); ok {
		tasks = sharded.OnShard(0)
	}
	// The scheduler of the slots and of the manual runs takes no webhook
	// policy: the webhook of a schedule is checked when the schedule is
	// written. A slot of a schedule stored under an older policy still creates
	// its task, and the callback client refuses the delivery; refusing the
	// create would give up every slot. It takes no declared limits for the same
	// reason: a jitter may be longer than the delay a client can ask for.
	creator := services.NewSchedulerService(
		tasks, callback, rt.loc, time.Now,
		rt.cfg.DefaultLeaseSeconds, rt.cfg.RequeueInspectLimit, rt.cfg.MaxAttemptsDefault,
		rt.cfg.BackoffPolicy, rt.cfg.BackoffBaseSeconds, rt.cfg.BackoffMaxSeconds,
	)
	opts := schedulesapp.RunnerOptions{
		Logger: rt.logger, LeaderGate: rt.firesSchedules,
		Upgraded: func() bool { return rt.gate.Enabled(clusterversion.SchedulesV2) },
		Reasons:  func() bool { return rt.gate.Enabled(clusterversion.ScheduleReasons) },
	}
	rt.background(schedulesapp.NewRunner(store, creator, schedulesapp.ParseCron, opts).Start)
	available := func() error { return rt.gate.Require(clusterversion.ScheduleCatalog) }
	return schedulesapp.NewService(schedulesapp.NewGatedStore(store, available), schedulesapp.ParseCron, time.Now,
		schedulesapp.WithWebhookPolicy(rt.webhookPolicy),
		schedulesapp.WithQueuePolicy(rt.dbs[0]),
		schedulesapp.WithTasks(creator),
		schedulesapp.WithLimits(declaredLimits(rt.cfg)),
		schedulesapp.WithUpgraded(func() error { return rt.gate.Require(clusterversion.SchedulesV2) }),
	)
}

// firesSchedules reports whether this node is the one that fires schedules.
func (rt *pebbleRuntime) firesSchedules() bool {
	if !rt.gate.Enabled(clusterversion.ScheduleCatalog) {
		return false
	}
	return !rt.cfg.Raft.Enabled || rt.raftNodes[0].IsLeader()
}

// errNoRoute answers a path, or a method, that the API does not have.
var errNoRoute = domain.ErrNotFound.Withf("no such route")

// answerPanic answers a request whose handler panicked, after gin wrote the
// stack to the log.
func answerPanic(c *gin.Context, recovered any) {
	if c.Writer.Written() {
		c.Abort()
		return
	}
	apierror.Write(c, fmt.Errorf("the handler panicked: %v", recovered))
}

func (rt *pebbleRuntime) httpEngine() *gin.Engine {
	hideRouteList()
	engine := gin.New()
	engine.Use(rt.sendAway)
	engine.NoRoute(func(c *gin.Context) { apierror.Write(c, errNoRoute) })
	if rt.cfg.AccessLog {
		engine.Use(middleware.AccessLogMiddleware(accessLogger(rt.cfg)))
	}
	engine.Use(gin.CustomRecovery(answerPanic), middleware.RequestIDMiddleware())
	if rt.cfg.TracingEnabled {
		engine.Use(middleware.TracingMiddleware(rt.cfg.TracingServiceName))
	} else {
		engine.Use(middleware.TraceContextMiddleware())
	}
	engine.Use(middleware.LoggerMiddleware(rt.logger))
	return engine
}

// sendAway has a client open another connection for its next request while this node
// stops. A load balancer leads that one to another node, and a connection that is open
// already stays where it is.
func (rt *pebbleRuntime) sendAway(c *gin.Context) {
	if rt.leaving.Load() {
		c.Header("Connection", "close")
	}
}

// accessLogger returns the logger of the access log. It writes to the log of the
// server and in its format, but whatever logLevel says: whoever sets accessLog has
// asked for these lines.
func accessLogger(cfg *config.Config) *slog.Logger {
	everything := *cfg
	everything.LogLevel = "info"
	return everything.Logger(os.Stdout)
}

func (rt *pebbleRuntime) newApplication(engine *gin.Engine, scheduler services.SchedulerService, results services.ResultsService) *Application {
	topics := topicsapp.NewService(
		topicsapp.NewGatedStore(rt.topicStore, func() error { return rt.gate.Require(clusterversion.TopicCatalog) }), time.Now,
		topicsapp.WithDispatchLimits(func() error { return rt.gate.Require(clusterversion.DispatchLimits) }),
		topicsapp.WithConcurrencyKeys(func() error { return rt.gate.Require(clusterversion.ConcurrencyKeys) }),
		topicsapp.WithEnforcement(func() error { return rt.gate.Require(clusterversion.QueuePolicy) }),
	)
	rates := rt.cfg.RateLimit
	app := &Application{
		Config:     rt.cfg,
		Engine:     engine,
		Scheduler:  scheduler,
		Results:    results,
		Topics:     topics,
		Audit:      auditapp.NewTrail(pebblestore.NewAuditStore(rt.dbs...), func() bool { return rt.gate.Enabled(clusterversion.AuditTrail) }, time.Now, rt.logger),
		Logger:     rt.logger,
		TZ:         rt.loc,
		RateLimits: ratelimit.NewAPI(rt.limiter, ratelimit.Bucket(rates.Producer), ratelimit.Bucket(rates.Worker), ratelimit.Bucket(rates.Admin)),
		Metrics:    prometheus.NewRegistry(),
		HTTPTLS:    rt.tls.http,

		TopicSubscriptions: topicsapp.NewSubscriptions(rt.topicStore, rt.taskRepo, rt.subscriptionsAvailable, rt.logger, time.Now),

		WorkerNames:   func() bool { return rt.gate.Enabled(clusterversion.WorkerNames) },
		ClusterReport: rt.member.report,
		CheckMember:   rt.checkMember,
		CheckServing:  rt.checkServing,
		Fatal:         rt.member.stopped,
	}
	app.Metrics.MustRegister(rt.startQueueGauges(), metrics.NewRetentionCollector(rt.retentionBehind))
	rt.attachRaft(app)
	rt.catchUp = newCatchUp(rt.raftNodes)
	app.Readiness = rt.newReadiness(app.RaftGroups)
	return app
}

// subscriptionsAvailable returns an error while some node of the cluster may not
// know the subscriptions of a topic (ADR 0025). Such a node would work through the
// queue of a subscription without its policy, and delete a topic that has some.
func (rt *pebbleRuntime) subscriptionsAvailable() error {
	return rt.gate.Require(clusterversion.Subscriptions)
}

func (rt *pebbleRuntime) attachRaft(app *Application) {
	if !rt.cfg.Raft.Enabled {
		return
	}
	app.RaftGroups = make([]RaftGroupStatus, 0, len(rt.raftNodes))
	for _, node := range rt.raftNodes {
		if node != nil {
			app.RaftGroups = append(app.RaftGroups, node)
		}
	}
	app.Metrics.MustRegister(metrics.NewRaftCollector(rt.raftGroups))
	groups := make([]leaderforward.Leadership, len(rt.dbs))
	for i, db := range rt.dbs {
		groups[i] = db
	}
	app.LeaderForward = leaderforward.New(leaderforward.Config{
		Peers:   rt.directory.All,
		SelfID:  rt.cfg.Raft.SelfID,
		Groups:  groups,
		Logger:  rt.logger,
		DialTLS: rt.tls.dialPeers(leaderforward.DialTimeout),

		ClaimsUntil: rt.passedOn,
	})
	app.LeaderForward.ServeHere(app.Engine)
	app.Members = rt.newMembersService(app.LeaderForward)
}

// retentionBehind is how long ago the oldest finished task of each shard should have been
// removed.
func (rt *pebbleRuntime) retentionBehind() []time.Duration {
	behind := make([]time.Duration, len(rt.dbs))
	for shard, db := range rt.dbs {
		behind[shard] = db.RetentionBehind(time.Now())
	}
	return behind
}

// raftGroups is what this node knows of its Raft groups now, by shard.
func (rt *pebbleRuntime) raftGroups() []metrics.RaftGroup {
	groups := make([]metrics.RaftGroup, len(rt.raftNodes))
	for shard, node := range rt.raftNodes {
		groups[shard] = node.GroupState()
	}
	return groups
}

func (rt *pebbleRuntime) applyOptions(app *Application) error {
	for _, opt := range rt.opts {
		if err := opt(app); err != nil {
			rt.closeAfterFailure()
			return err
		}
	}
	return nil
}

// providerJWKS is the provider that the identity settings of each role
// configure when it has no block of its own.
const providerJWKS = "jwks"

// installValidators builds the configured producer and worker validators in
// one auth.Scope, so validators of the same JWKS URL share one key-set cache
// and a request that tries both waits for at most one refresh (ADR 0014). A
// validator that an option already installed stays.
func installValidators(app *Application, cfg *config.Config) error {
	scope := auth.NewScope()
	return errors.Join(
		installValidator(scope, &app.ProducerValidator, auth.ProviderConfig{Type: cfg.ProducerAuthProvider, Config: cfg.ProducerAuthConfig},
			"producerAuthProvider", "producerAuthConfig or, without it, identityServiceUrl, identityJwksUrl, identityIssuer and identityAudience"),
		installValidator(scope, &app.WorkerValidator, auth.ProviderConfig{Type: cfg.WorkerAuthProvider, Config: cfg.WorkerAuthConfig},
			"workerAuthProvider", "workerAuthConfig or, without it, workerJwksUrl, workerIssuer and workerAudience"),
	)
}

// installValidator builds the provider of one role. setting is the setting
// that names it and keySet are the settings that configure it when it is
// jwks: its own errors only say "audience is required".
func installValidator(scope *auth.Scope, installed *auth.Validator, provider auth.ProviderConfig, setting, keySet string) error {
	if *installed != nil || provider.Type == "" {
		return nil
	}
	v, err := auth.NewScopedValidator(scope, provider)
	switch {
	case err == nil:
		*installed = v
		return nil
	case provider.Type == providerJWKS:
		return fmt.Errorf("%s %q: %w (it is configured by %s)", setting, provider.Type, err, keySet)
	default:
		return fmt.Errorf("%s %q: %w", setting, provider.Type, err)
	}
}

func (rt *pebbleRuntime) openStreams(app *Application, scheduler services.SchedulerService, results services.ResultsService) (*Application, error) {
	members, watch := membersOnly(rt.checkServing), rt.watchLeaders()
	workerStream, err := startWorkerStreamServer(rt.cfg, scheduler, results, app.RateLimits, app.WorkerValidator, app.ProducerValidator, rt.workers, watch.Workers(), app.Readiness, rt.tls.workerStream, app.LeaderForward.Groups(), rt.logger, members)
	if err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	producerStream, err := startProducerStreamServer(rt.cfg, scheduler, app.Messages, app.RateLimits, app.Audit, app.ProducerValidator, watch.Producers(), app.Readiness, rt.tls.producerStream, app.LeaderForward.Groups(), rt.logger, members)
	if err != nil {
		stopGRPCServer(context.Background(), workerStream)
		rt.closeAfterFailure()
		return nil, err
	}
	app.Streams = peerversion.Streams{
		Worker:   workerStream.announced(rt.cfg.WorkerStreamAdvertiseAddr),
		Producer: producerStream.announced(rt.cfg.ProducerStreamAdvertiseAddr),
	}
	app.TracingShutdown = func(ctx context.Context) error {
		return rt.shutdown(ctx, workerStream, producerStream)
	}
	app.drain = &nodeDrain{
		rt: rt, ready: app.Readiness, workers: workerStream, producers: producerStream, trail: app.Audit,
		close: app.TracingShutdown, balancer: balancerTime,
	}
	if rt.cfg.Raft.Enabled {
		rt.startHandoverSeries(handoverShutdown)
	}
	rt.startStorageMonitor()
	rt.findOut()
	rt.startRaiser()
	rt.startGathering(app.gatherAfter)
	rt.watchStanding(workerStream, producerStream)
	rt.watchCatchUp()
	rt.followHistory()
	return app, nil
}

// startStorageMonitor samples the data volume (when guarded) and Pebble
// engine health on a timer.
func (rt *pebbleRuntime) startStorageMonitor() {
	rt.background(func(ctx context.Context) (wait func()) {
		var monitor sync.WaitGroup
		monitor.Go(func() {
			if rt.guard != nil {
				rt.guard.Run(ctx, rt.observeEngines)
				return
			}
			runEvery(ctx, diskguard.DefaultInterval, rt.observeEngines)
		})
		return monitor.Wait
	})
}

func (rt *pebbleRuntime) observeEngines() {
	var dispatch pebblestore.DispatchFootprint
	for i, db := range rt.dbs {
		shard := strconv.Itoa(i)
		db.ObserveEngineMetrics(shard)
		if i < len(rt.taskShards) && rt.taskShards[i] != nil {
			f := rt.taskShards[i].ObserveDispatchMetrics(shard)
			dispatch.Queues += f.Queues
			dispatch.Hints += f.Hints
			dispatch.InFlight += f.InFlight
			dispatch.Leases += f.Leases
			dispatch.Overflowed += f.Overflowed
		}
	}
	rt.observeMemoryPressure(time.Now(), dispatch)
}

// observeMemoryPressure publishes the Go heap against its soft limit and logs
// a rate-limited warning while the live heap stays near the limit or the GC
// keeps consuming CPU: the condition that pinned a Conveste leader and ended
// in an OOM kill without a single log line (ADR 0015). Logs are the only
// telemetry some installations keep, so the warning carries the dispatch
// footprint that explains most leader-only heap.
func (rt *pebbleRuntime) observeMemoryPressure(now time.Time, dispatch pebblestore.DispatchFootprint) {
	if rt.pressure == nil {
		rt.pressure = memlimit.NewPressureMonitor()
	}
	p := rt.pressure.Sample()
	metrics.MemoryGoLiveHeapBytes.Set(float64(p.LiveHeapBytes))
	metrics.MemoryGCCPUFraction.Set(p.GCCPUFraction)
	if !rt.pressure.ShouldWarn(now, p) {
		return
	}
	metrics.MemoryPressureWarnings.Inc()
	rt.logger.Warn(
		"memory pressure: live Go heap near the soft limit or GC consuming CPU",
		"event", "codeq_memory_pressure",
		"liveHeapBytes", p.LiveHeapBytes,
		"goLimitBytes", p.GoLimitBytes,
		"heapRatio", p.HeapRatio(),
		"gcCpuFraction", p.GCCPUFraction,
		"raftLeader", rt.leadsAnyGroup(),
		"dispatchQueues", dispatch.Queues,
		"dispatchHints", dispatch.Hints,
		"dispatchInFlight", dispatch.InFlight,
		"leases", dispatch.Leases,
		"dispatchOverflowedQueues", dispatch.Overflowed,
	)
}

// watchLeaders observes who leads the shards, for the streams of this node. It returns
// nil when no stream asks: without Raft, and without a listener for streams.
func (rt *pebbleRuntime) watchLeaders() *leaders.Watch {
	if !rt.cfg.Raft.Enabled || strings.TrimSpace(rt.cfg.WorkerStreamAddr+rt.cfg.ProducerStreamAddr) == "" {
		return nil
	}
	groups := make([]leaders.Group, len(rt.raftNodes))
	for shard, node := range rt.raftNodes {
		groups[shard] = node
	}
	watch := leaders.NewWatch(groups, rt.peers.Streams, rt.logger)
	rt.background(func(ctx context.Context) (wait func()) {
		var running sync.WaitGroup
		running.Go(func() { watch.Run(ctx) })
		return running.Wait
	})
	return watch
}

func (rt *pebbleRuntime) leadsAnyGroup() bool {
	for _, node := range rt.raftNodes {
		if node != nil && node.IsLeader() {
			return true
		}
	}
	return false
}

// runEvery calls fn immediately and then every interval until ctx ends.
func runEvery(ctx context.Context, interval time.Duration, fn func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		fn()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// background starts a loop that runs until the server stops. start gets the
// context that ends then, and returns a function that waits for the loop to end.
//
// Every loop that uses a store is started here. stopLoops waits for all of them
// before a store closes, because reading a closed store is a panic.
//
// The loop that syncs the stores is the exception. The streams and Raft commit
// after stopLoops too, and what they acknowledge counts on the next sync, so it
// ends last, in closeDBs.
func (rt *pebbleRuntime) background(start func(ctx context.Context) (wait func())) {
	rt.loops = append(rt.loops, start(rt.bgCtx))
}

// stopLoops tells the loops to stop and returns when the last one has ended. It can be
// called again.
//
// Raft is still open then, so a loop that waits for a commit gets its answer. It
// does not wait for long when the quorum is gone: this node gives up the lead
// within its leader lease, and that answers every commit in progress.
func (rt *pebbleRuntime) stopLoops() {
	if rt.bgCancel != nil {
		rt.bgCancel()
	}
	for _, wait := range rt.loops {
		wait()
	}
}

func (rt *pebbleRuntime) shutdown(ctx context.Context, worker, producer *grpcServerHandle) error {
	_ = rt.limiter.Close()
	rt.stopLoops()
	stopGRPCServers(ctx, worker, producer)
	rt.flushTracing(ctx)
	rt.closeRaft("raft close")
	rt.closeMux("mux acceptor close")
	return rt.closeDBs("pebble close")
}

func (rt *pebbleRuntime) closeAfterFailure() {
	if rt.limiter != nil {
		_ = rt.limiter.Close()
	}
	rt.stopLoops()
	rt.flushTracing(context.Background())
	rt.closeRaft("raft close after startup failure")
	if rt.mux != nil {
		_ = rt.mux.Close()
	}
	_ = rt.closeDBs("pebble close after startup failure") // it has acknowledged nothing
}

// closeRaft closes the groups side by side. One of them can take ten seconds: it waits
// for the answer of a member that has accepted a request and says nothing.
func (rt *pebbleRuntime) closeRaft(msg string) {
	var closing sync.WaitGroup
	for _, node := range rt.raftNodes {
		if node == nil {
			continue
		}
		closing.Go(func() {
			if err := node.Close(); err != nil {
				rt.logger.Warn(msg, "err", err)
			}
		})
	}
	closing.Wait()
}

func (rt *pebbleRuntime) closeMux(msg string) {
	if rt.mux == nil {
		return
	}
	if err := rt.mux.Close(); err != nil {
		rt.logger.Warn(msg, "err", err)
	}
}

// closeDBs syncs all stores and then closes them. A store that closes waits for its
// compaction, for seconds on a busy node, and when the process ends meanwhile, what is in
// its memory only is gone. An UnsyncedStopError says that a store could not be synced.
//
// It closes the first store last. That one holds the topics, and what is still
// going on in the other shards may ask for them.
func (rt *pebbleRuntime) closeDBs(msg string) error {
	rt.stopStorageSync()
	_ = rt.syncStores() // the store keeps an error for the call below
	for _, db := range slices.Backward(rt.dbs) {
		if err := db.Close(); err != nil {
			rt.logger.Warn(msg, "err", err)
		}
	}
	return rt.syncStores()
}
