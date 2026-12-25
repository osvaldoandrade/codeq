package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/cluster"
	"github.com/osvaldoandrade/codeq/internal/cluster/clusterpb"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/memlimit"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/providers"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/diskguard"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// validateClusterConfig checks the static cluster config is well-formed
// before any side-effect (listen, dial) so misconfigurations fail fast.
func validateClusterConfig(c config.ClusterConfig) error {
	if c.SelfID == "" {
		return errors.New("cluster.selfId is required when cluster.enabled=true")
	}
	if c.GRPCAddr == "" {
		return errors.New("cluster.grpcAddr is required when cluster.enabled=true")
	}
	if len(c.Nodes) == 0 {
		return errors.New("cluster.nodes is empty")
	}
	seen := make(map[string]bool, len(c.Nodes))
	selfFound := false
	for _, n := range c.Nodes {
		if n.ID == "" || n.GRPCAddr == "" {
			return fmt.Errorf("cluster node missing id/grpcAddr: %+v", n)
		}
		if seen[n.ID] {
			return fmt.Errorf("cluster node id %q listed twice", n.ID)
		}
		seen[n.ID] = true
		if n.ID == c.SelfID {
			selfFound = true
		}
	}
	if !selfFound {
		return fmt.Errorf("cluster.selfId %q not present in cluster.nodes", c.SelfID)
	}
	return nil
}

// pebbleConfig is the shape we expect when PersistenceProvider="pebble".
// "path" is the only required field; "fsyncOnCommit" can be flipped on for
// the durability-first tier (defaults to no-sync for max throughput).
type pebbleConfig struct {
	Path          string `json:"path"`
	FsyncOnCommit bool   `json:"fsyncOnCommit"`
	// NumShards enables Phase 8 single-node sharding. 0/1 keeps the
	// historical single-DB behavior. N>1 opens N independent Pebble
	// instances under Path/shard<i>/ and routes every task's keys by
	// hash(task_id) % N. Compaction, commit pipeline, and write
	// concurrency all parallelise across shards.
	NumShards int `json:"numShards"`
}

// pebbleRuntime is the composition root for one process. Each method
// owns one setup step so no function carries the whole startup graph.
type pebbleRuntime struct {
	cfg    *config.Config
	pc     pebbleConfig
	loc    *time.Location
	logger *slog.Logger
	// webhookPolicy is the outbound policy for the URLs clients ask the
	// server to call; webhook is the client that enforces it on every
	// callback and notification.
	webhookPolicy *webhookpolicy.Policy
	webhook       *http.Client
	opts          []ApplicationOption
	dbs           []*pebblestore.DB
	raftNodes     []*raftpkg.DB
	mux           *raftpkg.MuxAcceptor
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	taskShards    []*pebblestore.TaskRepository
	resultShards  []*pebblestore.ResultRepository
	taskRepo      repository.TaskRepository
	resultRepo    repository.ResultRepository
	subRepo       repository.SubscriptionRepository
	subs          services.SubscriptionService
	grpcSrv       *grpc.Server
	grpcLis       net.Listener
	pool          *cluster.ClientPool
	limiter       *ratelimit.InMemoryLimiter
	topicStore    *pebblestore.TopicStore
	guard         *diskguard.Guard
	monitorDone   chan struct{}
	// stopTracing flushes and stops the span exporter; nil until startTracing.
	stopTracing func(context.Context) error
	// pressure is used only by the storage monitor goroutine.
	pressure *memlimit.PressureMonitor
}

// newPebbleApplication constructs the Application stack on embedded Pebble.
// Rate limiting is process-local (one bucket map per process).
func newPebbleApplication(cfg *config.Config, opts ...ApplicationOption) (*Application, error) {
	rt := &pebbleRuntime{
		cfg:    cfg,
		loc:    locationOrUTC(cfg.Timezone),
		logger: slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})),
		opts:   opts,
	}
	rt.warnDeprecatedConfig()
	warnDevelopmentShortcuts(rt.logger, cfg)
	// The policy is built before any store opens, so a mistake in it stops
	// the start without side effects.
	policy, err := newWebhookPolicy(cfg)
	if err != nil {
		return nil, err
	}
	rt.webhookPolicy = policy
	rt.webhook = policy.HTTPClient(webhookTimeout)
	pc, err := parsePebbleConfig(cfg)
	if err != nil {
		return nil, err
	}
	rt.pc = pc
	// The guard runs before Pebble opens so a critically full volume
	// releases its reserve and the store can open and compact.
	if err = rt.openStorageGuard(); err != nil {
		return nil, err
	}
	rt.reclaimSnapshotSpace()
	rt.dbs, err = openPebbleShards(pc, rt.pebbleSizing())
	if err != nil {
		return nil, err
	}
	rt.bgCtx, rt.bgCancel = context.WithCancel(context.Background())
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

func locationOrUTC(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil || loc == nil {
		return time.UTC
	}
	return loc
}

func parsePebbleConfig(cfg *config.Config) (pebbleConfig, error) {
	var pc pebbleConfig
	if len(cfg.PersistenceConfig) > 0 {
		if err := json.Unmarshal(cfg.PersistenceConfig, &pc); err != nil {
			return pebbleConfig{}, fmt.Errorf("parse pebble PersistenceConfig: %w", err)
		}
	}
	if pc.Path == "" {
		pc.Path = "./codeq-pebble"
	}
	if err := os.MkdirAll(pc.Path, 0o700); err != nil {
		return pebbleConfig{}, fmt.Errorf("ensure pebble dir %s: %w", pc.Path, err)
	}
	if pc.NumShards <= 0 {
		pc.NumShards = 1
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
		"request/limit to at least minSafeLimitBytes or reduce numShards",
		"limitBytes", plan.LimitBytes, "shards", plan.Shards, "minSafeLimitBytes", plan.MinSafeLimitBytes,
		"cacheBytesPerShard", plan.CacheBytesPerShard, "memTableBytesPerShard", plan.MemTableBytesPerShard,
		"pebbleWorstCaseBytes", plan.PebbleBytes())
}

func openPebbleShards(pc pebbleConfig, sizing pebblestore.Options) ([]*pebblestore.DB, error) {
	dbs := make([]*pebblestore.DB, 0, pc.NumShards)
	for i := range pc.NumShards {
		db, err := openOnePebbleShard(pc, sizing, i)
		if err != nil {
			closePebbleDBs(dbs)
			return nil, err
		}
		dbs = append(dbs, db)
	}
	return dbs, nil
}

// shardDataPath is the Pebble directory of one shard; Raft keeps its log
// in that store and its snapshots under it.
func shardDataPath(pc pebbleConfig, idx int) string {
	if pc.NumShards > 1 {
		return fmt.Sprintf("%s/shard%d", pc.Path, idx)
	}
	return pc.Path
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
		return nil
	}
	mux, err := openMuxAcceptor(rt.cfg)
	if err != nil {
		return err
	}
	rt.mux = mux
	retain := rt.snapshotRetain()
	metrics.RaftSnapshotRetain.Set(float64(retain))
	for i, shardDB := range rt.dbs {
		rdb, err := openRaftShard(rt.bgCtx, rt.cfg, rt.pc, mux, i, shardDB, retain)
		if err != nil {
			return err
		}
		rt.raftNodes[i] = rdb
	}
	if rt.guard != nil {
		rt.guard.SetSnapshotSizer(rt.snapshotFootprint)
	}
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
		"snapshotRetain", retain)
	return nil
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

func openMuxAcceptor(cfg *config.Config) (*raftpkg.MuxAcceptor, error) {
	if !cfg.Raft.MuxEnabled {
		return nil, nil
	}
	acc, err := raftpkg.NewMuxAcceptorAdvertising(cfg.Raft.BindAddr, muxAdvertiseAddr(cfg), os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("raft mux acceptor: %w", err)
	}
	return acc, nil
}

func openRaftShard(ctx context.Context, cfg *config.Config, pc pebbleConfig, mux *raftpkg.MuxAcceptor, idx int, shardDB *pebblestore.DB, snapshotRetain int) (*raftpkg.DB, error) {
	shardPath := shardDataPath(pc, idx)
	raftCfg := raftpkg.Config{
		Path:          shardPath,
		FsyncOnCommit: pc.FsyncOnCommit,
		SelfID:        cfg.Raft.SelfID,
		Bootstrap:     cfg.Raft.Bootstrap,
		PeerHTTPAddrs: cfg.Raft.PeerHTTPAddrs,
		HeartbeatMS:   cfg.Raft.HeartbeatMS,
		ElectionMS:    cfg.Raft.ElectionMS,
		LeaderLeaseMS: cfg.Raft.LeaderLeaseMS,
		CommitMS:      cfg.Raft.CommitMS,
		// Resolved by snapshotRetain; zero/negative values select the raft
		// package defaults (2/2048).
		SnapshotRetain: snapshotRetain,
		TrailingLogs:   uint64(max(cfg.Raft.TrailingLogs, 0)), // #nosec G115 -- clamped non-negative
	}
	if err := applyShardTransport(cfg, mux, idx, &raftCfg); err != nil {
		return nil, err
	}
	if cfg.Raft.ApplyTimeoutSeconds > 0 {
		raftCfg.ApplyTimeout = time.Duration(cfg.Raft.ApplyTimeoutSeconds) * time.Second
	}
	if hook := raftBeforeApply; hook != nil {
		raftCfg.BeforeApply = func(index uint64) { hook(cfg.Raft.SelfID, index) }
	}
	rdb, err := raftpkg.OpenWithPebble(ctx, raftCfg, shardDB.Raw())
	if err != nil {
		return nil, fmt.Errorf("raft open shard %d: %w", idx, err)
	}
	shardDB.AttachReplicator(rdb)
	return rdb, nil
}

// muxAdvertiseAddr is the address this voter announces to its peers.
// hashicorp/raft records and compares votes by the candidate's advertised
// address, so voters that all advertised the shared wildcard listener
// ("[::]:7000") looked like one candidate and one term could elect two
// leaders. In a group of more than one voter each advertises its own peer
// address (Config.Validate guarantees they are distinct and dialable). A
// single voter has no competing candidate and keeps the listener address,
// exactly as before, whatever its own peers entry says.
func muxAdvertiseAddr(cfg *config.Config) string {
	if len(cfg.Raft.Peers) < 2 {
		return ""
	}
	return cfg.Raft.Peers[cfg.Raft.SelfID]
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
	for i, db := range rt.dbs {
		db.SetTopicPolicyReader(rt.topicStore)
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
	rt.subRepo = pebblestore.NewSubscriptionRepository(rt.dbs[0], rt.loc)
	if rt.pc.NumShards > 1 {
		if rt.cfg.Cluster.Enabled {
			return errors.New("pebble: cluster mode + intra-process shards not supported (pick one)")
		}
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
		return nil
	}
	if !rt.cfg.Cluster.Enabled {
		return nil
	}
	return rt.startCluster()
}

func (rt *pebbleRuntime) startCluster() error {
	if err := validateClusterConfig(rt.cfg.Cluster); err != nil {
		return err
	}
	nodes := make([]cluster.Node, 0, len(rt.cfg.Cluster.Nodes))
	for _, n := range rt.cfg.Cluster.Nodes {
		nodes = append(nodes, cluster.Node{ID: n.ID, GRPCAddr: n.GRPCAddr})
	}
	allNodes, err := cluster.NewRing(nodes)
	if err != nil {
		return err
	}
	ring, err := cluster.NewLocalRing(allNodes, rt.cfg.Cluster.SelfID)
	if err != nil {
		return err
	}
	rt.pool = cluster.NewClientPool()
	localBloom := cluster.NewBloom(1_000_000, 0.001)
	bloomCache := cluster.NewBloomCache(1_000_000, 0.001)
	lis, err := net.Listen("tcp", rt.cfg.Cluster.GRPCAddr)
	if err != nil {
		return fmt.Errorf("cluster gRPC listen %s: %w", rt.cfg.Cluster.GRPCAddr, err)
	}
	rt.grpcLis = lis
	rt.grpcSrv = grpc.NewServer()
	clusterpb.RegisterTaskNodeServer(rt.grpcSrv, &cluster.Server{
		NodeID:     rt.cfg.Cluster.SelfID,
		Tasks:      rt.taskShards[0],
		Results:    rt.resultShards[0],
		LocalBloom: localBloom,
	})
	go serveClusterGRPC(rt.grpcSrv, rt.grpcLis, rt.logger)
	rt.logger.Info("cluster mode enabled",
		"selfID", rt.cfg.Cluster.SelfID,
		"grpcAddr", rt.cfg.Cluster.GRPCAddr,
		"peers", len(nodes)-1)
	rt.taskRepo = cluster.NewTaskRouter(rt.taskShards[0], ring, rt.pool).
		WithBloomCache(bloomCache).
		WithLocalBloom(localBloom)
	rt.resultRepo = cluster.NewResultRouter(rt.resultShards[0], ring, rt.pool).
		WithBloomCache(bloomCache)
	cluster.NewGossiper(ring, rt.pool, bloomCache, time.Second, rt.logger).Start(rt.bgCtx)
	return nil
}

func serveClusterGRPC(srv *grpc.Server, lis net.Listener, logger *slog.Logger) {
	if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		logger.Error("cluster gRPC server stopped", "err", err)
	}
}

func (rt *pebbleRuntime) finish() (*Application, error) {
	rt.limiter = ratelimit.NewInMemoryLimiter()
	rt.startTracing()
	notifier, cleanup, callback := rt.notificationServices()
	rt.startReapers(callback)
	scheduler := services.NewSchedulerService(
		rt.taskRepo, notifier, callback, rt.loc, time.Now,
		rt.cfg.DefaultLeaseSeconds, rt.cfg.RequeueInspectLimit, rt.cfg.MaxAttemptsDefault,
		rt.cfg.BackoffPolicy, rt.cfg.BackoffBaseSeconds, rt.cfg.BackoffMaxSeconds,
		services.WithWebhookPolicy(rt.webhookPolicy),
	)
	results := services.NewResultsService(
		rt.resultRepo, providers.NewLocalUploader(rt.cfg.LocalArtifactsDir), callback, rt.logger, time.Now, rt.loc,
	)
	go cleanup.Start(rt.bgCtx)
	app := rt.newApplication(rt.httpEngine(), scheduler, results)
	app.Schedules = rt.startSchedules(notifier, callback)
	if err := rt.applyOptions(app); err != nil {
		return nil, err
	}
	if err := rt.installValidators(app); err != nil {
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

func (rt *pebbleRuntime) notificationServices() (services.NotifierService, services.SubscriptionCleanupService, services.ResultCallbackService) {
	rt.subs = services.NewSubscriptionService(rt.subRepo, rt.webhookPolicy)
	bucket := ratelimit.Bucket(rt.cfg.RateLimit.Webhook)
	notifier := services.NewNotifierService(rt.subRepo, rt.logger, rt.cfg.WebhookHmacSecret, rt.cfg.SubscriptionMinIntervalSeconds, rt.limiter, bucket, rt.webhook)
	cleanup := services.NewSubscriptionCleanupService(rt.subRepo, rt.logger, rt.cfg.SubscriptionCleanupIntervalSeconds)
	callback := services.NewResultCallbackService(
		rt.logger, rt.cfg.WebhookHmacSecret, rt.cfg.ResultWebhookMaxAttempts,
		rt.cfg.ResultWebhookBaseBackoffSeconds, rt.cfg.ResultWebhookMaxBackoffSeconds,
		rt.limiter, bucket, rt.webhook,
	)
	return notifier, cleanup, callback
}

func (rt *pebbleRuntime) startReapers(callback services.ResultCallbackService) {
	opts := pebblestore.ReaperOptions{
		BackoffPolicy:      rt.cfg.BackoffPolicy,
		BackoffBaseSeconds: rt.cfg.BackoffBaseSeconds,
		BackoffMaxSeconds:  rt.cfg.BackoffMaxSeconds,
		MaxAttemptsDefault: rt.cfg.MaxAttemptsDefault,
		DLQCallback: func(ctx context.Context, task domain.Task, rec domain.ResultRecord) {
			if callback != nil {
				callback.Send(ctx, task, rec)
			}
		},
	}
	for i, shardDB := range rt.dbs {
		shardOpts := opts
		repo := rt.taskShards[i]
		shardOpts.OnDelayed = repo.NoteDelayed
		if rt.cfg.Raft.Enabled && rt.raftNodes[i] != nil {
			ref := rt.raftNodes[i]
			shardOpts.LeaderGate = ref.IsLeader
			// Sweep only after the leader's barrier and dispatch rebuild
			// (ADR 0015), never on a state older than the committed log.
			shardOpts.LeaderReady = repo.EnsureLeaderDispatch
		}
		pebblestore.NewReaper(shardDB, rt.loc, rt.logger, shardOpts).Start(rt.bgCtx)
	}
}

// startSchedules wires the recurring schedule catalog on the first shard
// and, when this deployment can fire each slot exactly once, starts the
// runner gated on that shard's leadership (ADR 0006). Scheduled tasks are
// created on the first shard too, so the runner never depends on the
// leaders of the other shards.
func (rt *pebbleRuntime) startSchedules(notifier services.NotifierService, callback services.ResultCallbackService) *schedulesapp.Service {
	if rt.cfg.Cluster.Enabled {
		return schedulesapp.NewUnavailableService("cluster mode keeps one catalog per node; use Raft for replicated schedules")
	}
	if rt.cfg.Raft.Enabled && strings.TrimSpace(rt.cfg.Raft.ScheduleCatalogProtocol) != "v1" {
		return schedulesapp.NewUnavailableService("raft.scheduleCatalogProtocol=v1 is required for replicated schedules")
	}
	store := pebblestore.NewScheduleStore(rt.dbs[0])
	var tasks repository.TaskRepository = rt.taskShards[0]
	if sharded, ok := rt.taskRepo.(*pebblestore.ShardedTaskRepository); ok {
		tasks = sharded.OnShard(0)
	}
	// The runner's scheduler takes no webhook policy: the webhook of a
	// schedule is checked when the schedule is written. A slot of a schedule
	// stored under an older policy still creates its task, and the callback
	// client refuses the delivery; refusing the create would fail the same
	// slot again on every tick.
	creator := services.NewSchedulerService(
		tasks, notifier, callback, rt.loc, time.Now,
		rt.cfg.DefaultLeaseSeconds, rt.cfg.RequeueInspectLimit, rt.cfg.MaxAttemptsDefault,
		rt.cfg.BackoffPolicy, rt.cfg.BackoffBaseSeconds, rt.cfg.BackoffMaxSeconds,
	)
	opts := schedulesapp.RunnerOptions{Logger: rt.logger}
	if rt.cfg.Raft.Enabled && len(rt.raftNodes) > 0 && rt.raftNodes[0] != nil {
		opts.LeaderGate = rt.raftNodes[0].IsLeader
	}
	schedulesapp.NewRunner(store, creator, schedulesapp.ParseCron, opts).Start(rt.bgCtx)
	return schedulesapp.NewService(store, schedulesapp.ParseCron, time.Now, schedulesapp.WithWebhookPolicy(rt.webhookPolicy))
}

func (rt *pebbleRuntime) httpEngine() *gin.Engine {
	engine := gin.New()
	engine.Use(gin.Recovery(), middleware.RequestIDMiddleware())
	if rt.cfg.TracingEnabled {
		engine.Use(middleware.TracingMiddleware(rt.cfg.TracingServiceName))
	}
	engine.Use(middleware.LoggerMiddleware(rt.logger))
	return engine
}

func (rt *pebbleRuntime) newApplication(engine *gin.Engine, scheduler services.SchedulerService, results services.ResultsService) *Application {
	topicService := topicsapp.NewService(rt.topicStore, time.Now)
	if rt.cfg.Raft.Enabled && strings.TrimSpace(rt.cfg.Raft.TopicCatalogProtocol) != "v1" {
		topicService = topicsapp.NewUnavailableService(
			"raft.topicCatalogProtocol=v1 is required for replicated topic catalog writes",
		)
	}
	app := &Application{
		Config:      rt.cfg,
		Engine:      engine,
		Scheduler:   scheduler,
		Results:     results,
		Subs:        rt.subs,
		Topics:      topicService,
		Logger:      rt.logger,
		TZ:          rt.loc,
		RateLimiter: rt.limiter,
	}
	rt.attachRaft(app)
	app.Readiness = rt.newReadiness(app.RaftGroups)
	return app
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
	groups := make([]leaderforward.Leadership, len(rt.dbs))
	for i, db := range rt.dbs {
		groups[i] = db
	}
	app.LeaderForward = leaderforward.New(leaderforward.Config{
		PeerHTTPAddrs: rt.cfg.Raft.PeerHTTPAddrs,
		SelfID:        rt.cfg.Raft.SelfID,
		Groups:        groups,
		Logger:        rt.logger,
	})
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

// installValidators builds the configured producer and worker validators in
// one auth.Scope, so validators of the same JWKS URL share one key-set cache
// and a request that tries both waits for at most one refresh (ADR 0014).
func (rt *pebbleRuntime) installValidators(app *Application) error {
	scope := auth.NewScope()
	if app.ProducerValidator == nil && rt.cfg.ProducerAuthProvider != "" {
		v, err := auth.NewScopedValidator(scope, auth.ProviderConfig{Type: rt.cfg.ProducerAuthProvider, Config: rt.cfg.ProducerAuthConfig})
		if err != nil {
			rt.closeAfterFailure()
			return err
		}
		app.ProducerValidator = v
	}
	if app.WorkerValidator == nil && rt.cfg.WorkerAuthProvider != "" {
		v, err := auth.NewScopedValidator(scope, auth.ProviderConfig{Type: rt.cfg.WorkerAuthProvider, Config: rt.cfg.WorkerAuthConfig})
		if err != nil {
			rt.closeAfterFailure()
			return err
		}
		app.WorkerValidator = v
	}
	return nil
}

func (rt *pebbleRuntime) openStreams(app *Application, scheduler services.SchedulerService, results services.ResultsService) (*Application, error) {
	workerStream, err := startWorkerStreamServer(rt.cfg, scheduler, results, app.WorkerValidator, app.ProducerValidator, rt.logger)
	if err != nil {
		rt.closeAfterFailure()
		return nil, err
	}
	producerStream, err := startProducerStreamServer(rt.cfg, scheduler, app.ProducerValidator, rt.logger)
	if err != nil {
		stopGRPCServer(context.Background(), workerStream)
		rt.closeAfterFailure()
		return nil, err
	}
	app.TracingShutdown = func(ctx context.Context) error {
		return rt.shutdown(ctx, workerStream, producerStream)
	}
	rt.startStorageMonitor()
	return app, nil
}

// startStorageMonitor samples the data volume (when guarded) and Pebble
// engine health on a timer. It is the last startup step so every failure
// path before it never has to stop it.
func (rt *pebbleRuntime) startStorageMonitor() {
	rt.monitorDone = make(chan struct{})
	go func() {
		defer close(rt.monitorDone)
		if rt.guard != nil {
			rt.guard.Run(rt.bgCtx, rt.observeEngines)
			return
		}
		runEvery(rt.bgCtx, diskguard.DefaultInterval, rt.observeEngines)
	}()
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

// stopStorageMonitor waits for the monitor so it never samples a closed DB.
func (rt *pebbleRuntime) stopStorageMonitor() {
	if rt.monitorDone != nil {
		<-rt.monitorDone
	}
}

func (rt *pebbleRuntime) shutdown(ctx context.Context, worker, producer *grpcServerHandle) error {
	_ = rt.limiter.Close()
	rt.bgCancel()
	rt.stopStorageMonitor()
	stopGRPCServer(ctx, &grpcServerHandle{srv: rt.grpcSrv, lis: rt.grpcLis})
	stopGRPCServer(ctx, worker)
	stopGRPCServer(ctx, producer)
	rt.flushTracing(ctx)
	if rt.pool != nil {
		_ = rt.pool.Close()
	}
	rt.closeRaft("raft close")
	rt.closeMux("mux acceptor close")
	rt.closeDBs("pebble close")
	return nil
}

func (rt *pebbleRuntime) closeAfterFailure() {
	if rt.limiter != nil {
		_ = rt.limiter.Close()
	}
	if rt.bgCancel != nil {
		rt.bgCancel()
	}
	if rt.grpcSrv != nil {
		rt.grpcSrv.Stop()
	}
	if rt.grpcLis != nil {
		_ = rt.grpcLis.Close()
	}
	rt.flushTracing(context.Background())
	if rt.pool != nil {
		_ = rt.pool.Close()
	}
	rt.closeRaft("raft close after startup failure")
	if rt.mux != nil {
		_ = rt.mux.Close()
	}
	rt.closeDBs("pebble close after startup failure")
}

func (rt *pebbleRuntime) closeRaft(msg string) {
	for _, node := range rt.raftNodes {
		if node == nil {
			continue
		}
		if err := node.Close(); err != nil {
			rt.logger.Warn(msg, "err", err)
		}
	}
}

func (rt *pebbleRuntime) closeMux(msg string) {
	if rt.mux == nil {
		return
	}
	if err := rt.mux.Close(); err != nil {
		rt.logger.Warn(msg, "err", err)
	}
}

func (rt *pebbleRuntime) closeDBs(msg string) {
	for _, db := range rt.dbs {
		if err := db.Close(); err != nil {
			rt.logger.Warn(msg, "err", err)
		}
	}
}
