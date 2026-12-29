package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The in-process clusters of this package raise their version within
// milliseconds instead of seconds.
func init() { raiseRetry = 20 * time.Millisecond }

// build is the release a node of a versionCluster runs.
type build int

const (
	// current is this build.
	current build = iota
	// noRoute stands for v0.5.x, which has no GET /version.
	noRoute
	// buildOnly stands for v0.6.x, whose /version names the build only.
	buildOnly
)

// versionNode is one member of a versionCluster. Its HTTP address and its
// data directory survive a restart, so a test can stop it and start another
// build in its place.
type versionNode struct {
	id      string
	dir     string
	server  *httptest.Server
	handler atomic.Value // http.Handler of the running application
	asked   atomic.Int64 // GET /version requests of the leader
	app     *Application
}

func (n *versionNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/version" && r.Header.Get("Authorization") == "" {
		n.asked.Add(1)
	}
	h, _ := n.handler.Load().(http.HandlerFunc)
	if h == nil {
		// A follower that still takes this node for the leader passes the answer
		// on, so it is one that a client may get.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"leader_unavailable","message":"down"}`))
		return
	}
	h(w, r)
}

// stop shuts the node down as SIGTERM does.
func (n *versionNode) stop() {
	n.handler.Store(http.HandlerFunc(nil))
	if n.app != nil {
		_ = n.app.TracingShutdown(context.Background())
		n.app = nil
	}
}

// versionCluster is a Raft cluster whose nodes can run different builds.
type versionCluster struct {
	t         *testing.T
	allowed   []string // what the test does not hold to the OpenAPI document
	raftPeers map[string]string
	httpPeers map[string]string
	nodes     []*versionNode
}

func newVersionCluster(t *testing.T) *versionCluster {
	t.Helper()
	c := &versionCluster{t: t, raftPeers: map[string]string{}, httpPeers: map[string]string{}}
	ports := pickThreeFreePorts(t)
	for i, id := range []string{topicNodeOne, topicNodeTwo, topicNodeThree} {
		n := &versionNode{id: id, dir: t.TempDir() + "/pebble"}
		n.server = httptest.NewServer(n)
		c.raftPeers[id], c.httpPeers[id] = "127.0.0.1:"+ports[i], n.server.URL
		c.nodes = append(c.nodes, n)
		t.Cleanup(func() { n.stop(); n.server.Close() })
	}
	return c
}

// config is the configuration of one node: no catalog protocol is set, as in
// a cluster that never used the catalogs.
func (c *versionCluster) config(n *versionNode) *config.Config {
	cfg := newTopicPebbleConfig(c.t, n.dir)
	cfg.Raft = config.RaftConfig{
		Enabled: true, SelfID: n.id, BindAddr: c.raftPeers[n.id], Bootstrap: n == c.nodes[0], Peers: c.raftPeers, PeerHTTPAddrs: c.httpPeers,
		MuxEnabled: true, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	steadyTimeouts(&cfg.Raft)
	return cfg
}

// tryStart starts a node with the given build, after change has edited its
// configuration.
func (c *versionCluster) tryStart(n *versionNode, b build, change func(*config.Config)) error {
	c.t.Helper()
	cfg := c.config(n)
	if change != nil {
		change(cfg)
	}
	if err := cfg.Validate(); err != nil {
		c.t.Fatalf("[%s] validate: %v", n.id, err)
	}
	if b != current {
		// The build knows no cluster version, so it neither raises one nor
		// can run at one.
		latest := buildVersions
		buildVersions = func() clusterversion.Range { return clusterversion.Range{} }
		defer func() { buildVersions = latest }()
	}
	app, err := NewApplication(cfg)
	if err != nil {
		return err
	}
	SetupMappings(app)
	n.app = app
	checked := openapi.Check(c.t, app.Engine)
	checked.Allow(c.allowed...)
	n.handler.Store(asBuild(checked, b))
	return nil
}

func (c *versionCluster) start(n *versionNode, b build, change func(*config.Config)) {
	c.t.Helper()
	if err := c.tryStart(n, b, change); err != nil {
		c.t.Fatalf("[%s] start: %v", n.id, err)
	}
}

// restart stops a node and starts the given build on its directory.
func (c *versionCluster) restart(n *versionNode, b build, change func(*config.Config)) {
	c.t.Helper()
	n.stop()
	c.start(n, b, change)
}

// isQueueControl reports whether a path is one of the routes that pause, resume
// and purge a queue. They came with v0.7.0.
func isQueueControl(route string) bool {
	return strings.HasPrefix(route, pathAdminQueues) && slices.Contains([]string{pauseAction, endOfPause, purgeAction}, path.Base(route))
}

// isManualRun reports whether a path is the route that runs a schedule by hand,
// which came with v0.7.0 too.
func isManualRun(route string) bool {
	return strings.HasPrefix(route, pathAdmin+"/schedules/") && path.Base(route) == "run"
}

// isCancel reports whether a path is the route that cancels a task, which came
// with v0.7.0 too.
func isCancel(route string) bool {
	return strings.HasPrefix(route, pathTasks) && path.Base(route) == "cancel"
}

// isFanOut reports whether a path belongs to the subscriptions of a topic or
// publishes to it. These routes came with v0.9.0.
func isFanOut(route string) bool {
	return strings.HasPrefix(route, pathAdmin+"/topics/") && strings.Contains(route, "/subscriptions") ||
		strings.HasPrefix(route, "/v1/codeq/topics/")
}

// asBuild answers GET /version the way the given release does, and has no
// route that came after it.
func asBuild(engine http.Handler, b build) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version" && b == noRoute:
			http.NotFound(w, r)
		case b != current && (isQueueControl(r.URL.Path) || isManualRun(r.URL.Path) || isCancel(r.URL.Path) || isFanOut(r.URL.Path)):
			http.NotFound(w, r)
		case r.URL.Path == "/version" && b == buildOnly:
			_, _ = w.Write([]byte(`{"version":"0.6.0","commit":"abc","builtAt":"unknown","goVersion":"go1.26"}`))
		default:
			engine.ServeHTTP(w, r)
		}
	}
}

// waitWrites waits until some node of the cluster acknowledges a create,
// through whichever node leads.
func (c *versionCluster) waitWrites() {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "the cluster to accept a write", func() bool {
		status, _ := doJSON(c.t, context.Background(), http.MethodPost, c.nodes[0].server.URL+pathTasks, fwdToken,
			map[string]any{keyCommand: fwdCommand, keyPayload: map[string]int{"n": 1}}, nil)
		return status == http.StatusAccepted
	})
}

// waitRounds waits until the leader has asked a node a few more times. The
// version would have risen by then if that node did not hold it back.
func (c *versionCluster) waitRounds(n *versionNode) {
	c.t.Helper()
	target := n.asked.Load() + 5
	wait.Until(c.t, 20*time.Second, "the leader to ask "+n.id+" for its build", func() bool { return n.asked.Load() >= target })
}

// requireVersion fails unless every running node is at version v.
func (c *versionCluster) requireVersion(v clusterversion.Version) {
	c.t.Helper()
	for _, n := range c.nodes {
		if n.app == nil {
			continue
		}
		if r := n.app.ClusterReport(); r.Current != v {
			c.t.Fatalf("%s is at cluster version %d, want %d", n.id, r.Current, v)
		}
	}
}

// waitVersion waits until every node is at version v and returns the ID of
// the cluster, which all of them name.
func (c *versionCluster) waitVersion(v clusterversion.Version) string {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "every node to reach the cluster version", func() bool {
		for _, n := range c.nodes {
			if n.app.ClusterReport().Current != v {
				return false
			}
		}
		return true
	})
	id := c.nodes[0].app.ClusterReport().ClusterID
	for _, n := range c.nodes {
		if r := n.app.ClusterReport(); r.ClusterID != id || id == "" {
			c.t.Fatalf("%s belongs to cluster %q and %s to %q", c.nodes[0].id, id, n.id, r.ClusterID)
		}
	}
	return id
}

// putTopic and putSchedule write one entry of each catalog through a node,
// whichever node leads.
func (c *versionCluster) putCatalogs(n *versionNode) (topic, schedule int) {
	c.t.Helper()
	ctx := context.Background()
	topic, _ = doJSON(c.t, ctx, http.MethodPut, n.server.URL+topicAdminEndpoint, fwdToken, topicTestPolicy(20), nil)
	schedule, _ = doJSON(c.t, ctx, http.MethodPut, n.server.URL+scheduleEndpoint, fwdToken,
		map[string]any{keyCron: "@every 1s", keyCommand: scheduleCommand}, nil)
	return topic, schedule
}

func pinAt(v int) func(*config.Config) {
	return func(cfg *config.Config) { cfg.Raft.MaxClusterVersion = &v }
}

// The rolling upgrade of a three-node cluster: the version stays at 0 while
// one member runs the previous release, and rises by itself when the last one
// arrives. The catalogs open with it.
func TestTheClusterVersionRisesOnceEveryMemberReportsTheNewBuild(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	// The bootstrap node starts last, so that its peers listen already.
	c.start(two, noRoute, nil)
	c.start(three, buildOnly, nil)
	c.start(one, current, nil)
	c.waitWrites()
	c.requireVersion(0)
	if topic, schedule := c.putCatalogs(one); topic != http.StatusServiceUnavailable || schedule != http.StatusServiceUnavailable {
		t.Fatalf("one new node of three: topic %d, schedule %d, want 503", topic, schedule)
	}

	// Two new and one old: whichever new node leads keeps asking the old one.
	c.restart(two, current, nil)
	c.waitWrites()
	moveLeadershipOff(c, three)
	c.waitRounds(three)
	c.requireVersion(0)

	c.restart(three, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	for _, n := range c.nodes {
		if topic, schedule := c.putCatalogs(n); topic >= 300 || schedule >= 300 {
			t.Fatalf("after the raise, through %s: topic %d, schedule %d", n.id, topic, schedule)
		}
	}
	waitReady(t, one.server.URL, 1, 20*time.Second)

	// The version is stored: a node is at it as soon as it has started.
	n := c.nodes[1]
	c.restart(n, current, nil)
	if r := n.app.ClusterReport(); r.Current != clusterversion.Build().Max {
		t.Fatalf("a restarted node is at version %d", r.Current)
	}
}

// moveLeadershipOff restarts a node until another one leads.
func moveLeadershipOff(c *versionCluster, n *versionNode) {
	c.t.Helper()
	for range 10 {
		if !n.app.RaftGroups[0].IsLeader() {
			return
		}
		c.restart(n, buildOnly, nil)
		c.waitWrites()
	}
	c.t.Fatalf("%s keeps leading", n.id)
}

// startBehindAnOldLeader starts a cluster whose leader runs the previous release
// and whose other nodes run this build.
func startBehindAnOldLeader(t *testing.T) (c *versionCluster, old *versionNode, upgraded []*versionNode) {
	t.Helper()
	c = newVersionCluster(t)
	old, upgraded = c.nodes[0], c.nodes[1:]
	for _, n := range upgraded {
		c.start(n, current, nil)
	}
	c.start(old, buildOnly, nil) // it bootstraps the cluster, so it leads first
	c.waitWrites()
	for !old.app.RaftGroups[0].IsLeader() {
		for _, n := range upgraded {
			if n.app.RaftGroups[0].IsLeader() {
				c.restart(n, current, nil)
			}
		}
		c.waitWrites()
	}
	for _, n := range upgraded {
		wait.Until(t, wait.DefaultTimeout, n.id+" to hear that it is a member", func() bool { return n.app.CheckServing() == nil })
	}
	return c, old, upgraded
}

// A pin on any member holds the whole cluster, whoever leads, and the pinned
// cluster writes nothing the previous release does not know.
func TestAPinOnOneMemberHoldsTheClusterVersion(t *testing.T) {
	parallelCluster(t)
	c := newVersionCluster(t)
	pinned := c.nodes[2]
	c.start(c.nodes[1], current, nil)
	c.start(pinned, current, pinAt(0))
	c.start(c.nodes[0], current, nil)
	c.waitWrites()
	for pinned.app.RaftGroups[0].IsLeader() {
		// A pinned leader asks nobody; another one has to see the pin.
		c.restart(pinned, current, pinAt(0))
		c.waitWrites()
	}
	c.waitRounds(pinned)
	c.requireVersion(0)
	for _, n := range c.nodes {
		if r := n.app.ClusterReport(); r.ClusterID != "" {
			t.Fatalf("%s names cluster %s before the first raise", n.id, r.ClusterID)
		}
	}
	status, body := healthGet(t, pinned.server.URL, "/version")
	if status != http.StatusOK || !strings.Contains(body, `"clusterVersion":0,"pinnedClusterVersion":0`) {
		t.Fatalf("GET /version of the pinned node = %d %s", status, body)
	}

	c.restart(pinned, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	// A pin that comes too late does not lower the version.
	c.restart(pinned, current, pinAt(0))
	c.requireVersion(clusterversion.Build().Max)
}

// A build the cluster has moved past must not run in it: not on a directory
// that has seen the raise, and not on an empty one, where it learns of the
// raise from the leader.
func TestAnOlderBuildCannotJoinARaisedCluster(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	c.start(c.nodes[1], current, nil)
	c.start(c.nodes[2], current, nil)
	c.start(c.nodes[0], current, nil)
	c.waitVersion(clusterversion.Build().Max)

	old := c.nodes[2]
	old.stop()
	err := c.tryStart(old, buildOnly, nil)
	var unsupported *clusterversion.UnsupportedError
	if !errors.As(err, &unsupported) || unsupported.Cluster != clusterversion.Build().Max || !strings.Contains(err.Error(), old.dir) {
		t.Fatalf("an older build on a raised directory: %v, want an UnsupportedError that names the directory", err)
	}

	if err := os.RemoveAll(old.dir); err != nil {
		t.Fatal(err)
	}
	c.start(old, buildOnly, nil)
	select {
	case err := <-old.app.Fatal:
		if !errors.As(err, &unsupported) {
			t.Fatalf("Fatal = %v, want an UnsupportedError", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("an older build stayed in a raised cluster")
	}
	if r := old.app.ClusterReport(); r.Current != 0 || r.ClusterID != "" {
		t.Fatalf("the older build took the record over: %+v", r)
	}
}

// A volume of another cluster is refused before Raft can mix the two logs.
func TestANodeOfAnotherClusterRefusesToJoin(t *testing.T) {
	parallelCluster(t)
	c := newVersionCluster(t)
	c.start(c.nodes[1], current, nil)
	c.start(c.nodes[2], current, nil)
	c.start(c.nodes[0], current, nil)
	own := c.waitVersion(clusterversion.Build().Max)

	// A node without Raft is a cluster of its own.
	stranger := c.nodes[2]
	stranger.stop()
	stranger.dir = t.TempDir() + "/pebble"
	alone, err := NewApplication(newTopicPebbleConfig(t, stranger.dir))
	if err != nil {
		t.Fatal(err)
	}
	other := alone.ClusterReport().ClusterID
	if err := alone.TracingShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	err = c.tryStart(stranger, current, nil)
	var foreign *clusterversion.ForeignClusterError
	if !errors.As(err, &foreign) || foreign.Own != other || foreign.Other != own || foreign.Peer == "" {
		t.Fatalf("a directory of cluster %s in cluster %s: %v, want a ForeignClusterError that names a peer", other, own, err)
	}
	// With nobody to ask, the node finds out from the record in the log.
	c.start(stranger, current, func(cfg *config.Config) { cfg.Raft.PeerHTTPAddrs = nil })
	select {
	case err := <-stranger.app.Fatal:
		if !errors.As(err, &foreign) || foreign.Own != other || foreign.Other != own {
			t.Fatalf("Fatal = %v, want a ForeignClusterError", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a node of another cluster stayed")
	}
}

// Every shard of every node names the cluster, although only the first shard
// holds the record.
func TestEveryShardIsMarkedWithTheCluster(t *testing.T) {
	parallelCluster(t)
	c := newVersionCluster(t)
	sharded := func(cfg *config.Config) {
		cfg.PersistenceConfig = raftStorage(persistencePath(t, cfg), 3, false)
	}
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], current, sharded)
	}
	id := c.waitVersion(clusterversion.Build().Max)
	for _, n := range c.nodes {
		n.stop()
		stores, err := openPebbleShards(pebbleConfig{Path: n.dir, NumShards: 3}, testSizing(), openedDirectory(t, n.dir, 3), true)
		if err != nil {
			t.Fatal(err)
		}
		for i, db := range stores {
			m, found, err := datadir.ReadMarker(db.Raw())
			if err != nil || !found || m.ClusterID != id || m.ShardIndex != i || m.NumShards != 3 {
				t.Errorf("%s shard %d: marker %+v, %t, %v; want cluster %s", n.id, i, m, found, err, id)
			}
		}
		closePebbleDBs(stores)
	}
}

// The settings that used to enable the catalogs still do, whatever the
// cluster version is. Without them a held version keeps the catalogs closed.
func TestTheCatalogProtocolSettingsAreStillHonored(t *testing.T) {
	port := pickThreeFreePorts(t)[0]
	app := func(change func(*config.RaftConfig)) *Application {
		cfg := newTopicPebbleConfig(t, t.TempDir()+"/pebble")
		held := 0
		cfg.Raft = config.RaftConfig{
			Enabled: true, SelfID: topicNodeOne, BindAddr: "127.0.0.1:" + port, Bootstrap: true, MaxClusterVersion: &held,
			HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
		}
		change(&cfg.Raft)
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		a, err := NewApplication(cfg)
		if err != nil {
			t.Fatalf("NewApplication: %v", err)
		}
		SetupMappings(a)
		wait.Until(t, 10*time.Second, "the single voter to lead", a.RaftGroups[0].IsLeader)
		return a
	}
	put := func(a *Application) (topic, schedule int) {
		srv := httptest.NewServer(openapi.Check(t, a.Engine))
		defer srv.Close()
		ctx := context.Background()
		topic, _ = doJSON(t, ctx, http.MethodPut, srv.URL+topicAdminEndpoint, fwdToken, topicTestPolicy(20), nil)
		var body string
		schedule, body = doJSON(t, ctx, http.MethodPut, srv.URL+scheduleEndpoint, fwdToken, map[string]any{keyCron: "@hourly", keyCommand: scheduleCommand}, nil)
		if schedule == http.StatusServiceUnavailable &&
			(!strings.Contains(body, `"error":"feature_unavailable"`) || !strings.Contains(body, "raft.maxClusterVersion")) {
			t.Errorf("the refusal has another code, or does not say what holds the version: %s", body)
		}
		return topic, schedule
	}
	cases := map[string]struct {
		change          func(*config.RaftConfig)
		topic, schedule int
	}{
		"neither":  {func(*config.RaftConfig) {}, http.StatusServiceUnavailable, http.StatusServiceUnavailable},
		"topic":    {func(r *config.RaftConfig) { r.TopicCatalogProtocol = "v1" }, http.StatusCreated, http.StatusServiceUnavailable},
		"schedule": {func(r *config.RaftConfig) { r.ScheduleCatalogProtocol = " v1 " }, http.StatusServiceUnavailable, http.StatusCreated},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := app(tc.change)
			defer func() { _ = a.TracingShutdown(context.Background()) }()
			if topic, schedule := put(a); topic != tc.topic || schedule != tc.schedule {
				t.Fatalf("topic %d, schedule %d; want %d and %d", topic, schedule, tc.topic, tc.schedule)
			}
			if r := a.ClusterReport(); r.Current != 0 {
				t.Fatalf("the setting raised the cluster version to %d", r.Current)
			}
		})
	}
}

// A single voter has nobody to wait for.
func TestASingleVoterOpensTheCatalogsByItself(t *testing.T) {
	port := pickThreeFreePorts(t)[0]
	path := t.TempDir() + "/pebble"
	single, err := NewApplication(newTopicPebbleConfig(t, path))
	if err != nil {
		t.Fatal(err)
	}
	before := single.ClusterReport()
	if before.Current != clusterversion.Build().Max || before.ClusterID == "" || before.NodeID != "" {
		t.Fatalf("a node without Raft reports %+v, want the newest version at once", before)
	}
	if err := single.TracingShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The same directory as a Raft cluster of one: its record goes through
	// the log once, under the ID it had.
	cfg := newTopicPebbleConfig(t, path)
	cfg.Raft = config.RaftConfig{
		Enabled: true, SelfID: topicNodeOne, BindAddr: "127.0.0.1:" + port, Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeoutSeconds: 3,
	}
	voter, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = voter.TracingShutdown(context.Background()) }()
	wait.Until(t, 10*time.Second, "the topic catalog to open", func() bool {
		_, _, _, err := voter.Topics.Upsert(context.Background(), "acme", "events", topicTestPolicy(20))
		if err != nil && !errors.Is(err, domain.ErrFeatureUnavailable) && !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Fatalf("Upsert: %v", err)
		}
		return err == nil
	})
	if r := voter.ClusterReport(); r.Current != before.Current || r.ClusterID != before.ClusterID || r.NodeID != topicNodeOne {
		t.Fatalf("as a voter it reports %+v, want version %d of cluster %s", r, before.Current, before.ClusterID)
	}
}

// A node without Raft can hold its version back too, and keeps the catalogs
// it has always had.
func TestAPinHoldsANodeWithoutRaft(t *testing.T) {
	path := t.TempDir() + "/pebble"
	cfg := newTopicPebbleConfig(t, path)
	pinAt(0)(cfg)
	held, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r := held.ClusterReport(); r.Current != 0 || r.ClusterID != "" {
		t.Fatalf("a pinned node reports %+v", r)
	}
	if _, _, _, err := held.Topics.Upsert(context.Background(), "acme", "events", topicTestPolicy(20)); err != nil {
		t.Fatalf("a pinned node without Raft lost the topic catalog: %v", err)
	}
	if err := held.TracingShutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	free, err := NewApplication(newTopicPebbleConfig(t, path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = free.TracingShutdown(context.Background()) }()
	if r := free.ClusterReport(); r.Current != clusterversion.Build().Max {
		t.Fatalf("without the pin it reports %+v", r)
	}
}
