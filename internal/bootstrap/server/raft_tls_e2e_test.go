package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The servers of this package look for new certificates more often than every
// five seconds.
func init() { reloadInterval = 50 * time.Millisecond }

// clusterCerts holds the certificate files of each node of a cluster.
type clusterCerts struct {
	t    *testing.T
	ca   *pki.CA
	dirs map[string]string
}

func newClusterCerts(t *testing.T) *clusterCerts {
	t.Helper()
	return &clusterCerts{t: t, ca: pki.NewCA(t, "cluster"), dirs: map[string]string{}}
}

// issue gives a node a new certificate of ca, in the place of the one it has.
func (r *clusterCerts) issue(n *versionNode, ca *pki.CA, changes ...pki.Change) pki.Files {
	r.t.Helper()
	if r.dirs[n.id] == "" {
		r.dirs[n.id] = r.t.TempDir()
	}
	return pki.Write(r.t, r.dirs[n.id], ca.Issue(r.t, n.id, changes...), ca)
}

// certificateExpiry returns when the certificate of a listener expires. The
// nodes of a test share the metric: it is the last certificate one of them
// has loaded.
func certificateExpiry(t *testing.T, listener string) time.Time {
	t.Helper()
	return time.Unix(int64(labeledValue(t, "codeq_tls_certificate_expiry_timestamp_seconds", map[string]string{"setting": listener + ".certFile"})), 0)
}

// expire gives a running node a certificate that is valid for a few seconds,
// for the listener that reads the files of the node, and returns once they are
// over.
func (r *clusterCerts) expire(n *versionNode, listener string) {
	r.t.Helper()
	started := time.Now()
	for taken := false; !taken; {
		// A machine that is busy for longer than the certificate is valid finds
		// it expired and does not take it, so there may have to be another one.
		if time.Since(started) > time.Minute {
			r.t.Fatalf("%s does not take a certificate that expires soon", n.id)
		}
		until := time.Now().Add(3 * time.Second).Truncate(time.Second)
		r.issue(n, r.ca, pki.Valid(time.Now().Add(-time.Hour), until))
		taken = wait.Poll(time.Until(until), func() bool { return certificateExpiry(r.t, listener).Equal(until) })
	}
	wait.Until(r.t, 20*time.Second, "the certificate to expire", func() bool { return time.Now().After(certificateExpiry(r.t, listener)) })
}

// renew gives a running node a certificate that is valid again.
func (r *clusterCerts) renew(n *versionNode, listener string) {
	r.t.Helper()
	until := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	r.issue(n, r.ca, pki.Valid(time.Now().Add(-time.Hour), until))
	wait.Until(r.t, 20*time.Second, "the new certificate in the metric", func() bool { return certificateExpiry(r.t, listener).Equal(until) })
}

// mode returns the change that makes a node use its certificate for Raft.
func (r *clusterCerts) mode(n *versionNode, mode string, dialTLS bool, changes ...func(*config.Config)) func(*config.Config) {
	files := r.issue(n, r.ca)
	return func(cfg *config.Config) {
		cfg.TLS.Raft = config.TLSRaftConfig{
			TLSListenerConfig: config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA},
			Mode:              mode, DialTLS: dialTLS,
		}
		for _, change := range changes {
			change(cfg)
		}
	}
}

// tryCreate creates a task through one node. It returns the ID of the task, or
// "" when it was not acknowledged, and the status of the answer, 0 when there
// was none. It can be called from any goroutine.
func tryCreate(client *http.Client, n *versionNode) (id string, status int) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, n.server.URL+pathTasks,
		strings.NewReader(`{"command":"`+fwdCommand+`","payload":{"n":1}}`))
	if err != nil {
		return "", 0
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	var task struct {
		ID string `json:"id"`
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusAccepted || json.Unmarshal(body, &task) != nil {
		return "", resp.StatusCode
	}
	return task.ID, resp.StatusCode
}

// create waits until one of the nodes acknowledges a task and returns its ID.
func create(t *testing.T, what string, nodes ...*versionNode) (id string) {
	t.Helper()
	wait.Until(t, 20*time.Second, "a write "+what, func() bool {
		for _, n := range nodes {
			if id, _ = tryCreate(http.DefaultClient, n); id != "" {
				return true
			}
		}
		return false
	})
	return id
}

// has reports whether a node itself has a task: a read is never forwarded.
func has(t *testing.T, n *versionNode, id string) bool {
	t.Helper()
	status, _ := doJSON(t, context.Background(), http.MethodGet, n.server.URL+pathTasks+"/"+id, fwdToken, nil, nil)
	return status == http.StatusOK
}

func waitHas(t *testing.T, id string, nodes ...*versionNode) {
	t.Helper()
	for _, n := range nodes {
		wait.Until(t, 20*time.Second, n.id+" to have task "+id, func() bool { return has(t, n, id) })
	}
}

// without returns the nodes other than n.
func (c *versionCluster) without(n *versionNode) []*versionNode {
	return slices.DeleteFunc(slices.Clone(c.nodes), func(other *versionNode) bool { return other == n })
}

// load creates tasks one after the other, through each node in turn, for as
// long as the test runs, and remembers those the cluster acknowledged.
type load struct {
	mu    sync.Mutex
	acked []string
}

func startLoad(t *testing.T, c *versionCluster) (l *load, stop func() []string) {
	t.Helper()
	l = &load{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}, Timeout: 10 * time.Second}
	go func() {
		defer close(done)
		pace := time.NewTicker(10 * time.Millisecond)
		defer pace.Stop()
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-pace.C:
			}
			if id, _ := tryCreate(client, c.nodes[i%len(c.nodes)]); id != "" {
				l.mu.Lock()
				l.acked = append(l.acked, id)
				l.mu.Unlock()
			}
		}
	}()
	stop = sync.OnceValue(func() []string {
		cancel()
		<-done
		client.CloseIdleConnections()
		return l.acked
	})
	t.Cleanup(func() { stop() })
	return l, stop
}

// count returns how many tasks have been acknowledged so far.
func (l *load) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.acked)
}

// raftConnections returns the value of codeq_raft_connections_total. All the
// nodes of a test count into the same metric.
func raftConnections(t *testing.T, direction, outcome string) float64 {
	t.Helper()
	return labeledValue(t, "codeq_raft_connections_total", map[string]string{"direction": direction, "outcome": outcome})
}

// labeledValue returns the value of a counter or a gauge with these labels.
func labeledValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matches := true
			for _, label := range metric.GetLabel() {
				matches = matches && labels[label.GetName()] == label.GetValue()
			}
			if matches {
				return metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
			}
		}
	}
	return 0
}

// A cluster in production moves from plaintext to strict TLS through three
// rolling restarts while clients write to it. There is a quorum at every
// moment, whichever two nodes are up and whatever their modes are, and no
// acknowledged task is lost.
func TestARunningClusterMovesFromPlaintextToStrictTLS(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	certs := newClusterCerts(t)
	for _, i := range []int{1, 2, 0} { // the peers listen before node-1 bootstraps
		c.start(c.nodes[i], current, nil)
	}
	create(t, "in plaintext", c.nodes...)
	traffic, stop := startLoad(t, c)

	for _, step := range []struct {
		name, mode string
		dialTLS    bool
		// encrypts is whether the nodes that have restarted dial with TLS.
		encrypts bool
	}{
		{"accept TLS", config.RaftTLSPermissive, false, false},
		{"dial TLS", config.RaftTLSPermissive, true, true},
		{"require TLS", config.RaftTLSStrict, false, true},
	} {
		encrypted := raftConnections(t, "dialed", "tls")
		for _, n := range c.nodes {
			label := step.name + " on " + n.id
			n.stop()
			before := traffic.count()
			wait.Until(t, 20*time.Second, "writes while it restarts to "+label, func() bool { return traffic.count() >= before+3 })
			c.start(n, current, certs.mode(n, step.mode, step.dialTLS))
			// What an operator waits for before the next node: this one follows.
			waitHas(t, create(t, "after the restart to "+label, c.nodes...), n)
		}
		if got := raftConnections(t, "dialed", "tls") > encrypted; got != step.encrypts {
			t.Errorf("connections were dialed with TLS in the step %q = %v, want %v", step.name, got, step.encrypts)
		}
	}

	acked := stop()
	t.Logf("%d tasks acknowledged during the switch", len(acked))
	for _, n := range c.nodes {
		waitHas(t, acked[len(acked)-1], n)
		for _, id := range acked {
			if !has(t, n, id) {
				t.Errorf("%s lost task %s, which was acknowledged", n.id, id)
			}
		}
	}

	// Nobody speaks plaintext any more, not even to a node that comes back.
	accepted, dialed := raftConnections(t, "accepted", "plaintext"), raftConnections(t, "dialed", "plaintext")
	encrypted := raftConnections(t, "accepted", "tls")
	c.restart(c.nodes[0], current, certs.mode(c.nodes[0], config.RaftTLSStrict, false))
	waitHas(t, create(t, "in strict mode", c.nodes...), c.nodes...)
	if a, d := raftConnections(t, "accepted", "plaintext"), raftConnections(t, "dialed", "plaintext"); a != accepted || d != dialed {
		t.Errorf("%v plaintext connections accepted and %v dialed in strict mode, want none", a-accepted, d-dialed)
	}
	if raftConnections(t, "accepted", "tls") == encrypted {
		t.Error("the restarted node came back without a TLS connection")
	}
}

// With certificates required the cluster replicates, fails over and takes a
// node back, on the listener that the shards share and on one per shard. What
// shows no certificate of the cluster does not get in, and does not disturb it.
func TestAClusterThatRequiresCertificates(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	for name, layout := range map[string]func(*config.Config){
		"shared listener": func(cfg *config.Config) {
			cfg.PersistenceConfig = raftStorage(persistencePath(t, cfg), 2, false)
		},
		"own listener": func(cfg *config.Config) { cfg.Raft.MuxEnabled = false },
	} {
		t.Run(name, func(t *testing.T) {
			c := newVersionCluster(t)
			certs := newClusterCerts(t)
			strict := func(n *versionNode) func(*config.Config) {
				return certs.mode(n, config.RaftTLSStrict, false, layout)
			}
			for _, i := range []int{1, 2, 0} {
				c.start(c.nodes[i], current, strict(c.nodes[i]))
			}
			c.waitVersion(clusterversion.Build().Max)
			waitHas(t, create(t, "on the new cluster", c.nodes...), c.nodes...)

			// The node that leads the first shard goes away and comes back.
			var leader *versionNode
			wait.Until(t, 20*time.Second, "a leader of the first shard", func() bool {
				i := slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n.app.RaftGroups[0].IsLeader() })
				if i >= 0 {
					leader = c.nodes[i]
				}
				return i >= 0
			})
			leader.stop()
			left := c.without(leader)
			waitHas(t, create(t, "after the leader has gone", left...), left...)
			c.start(leader, current, strict(leader))
			waitHas(t, create(t, "with the old leader back", c.nodes...), c.nodes...)

			// In its place come nodes that are not of the cluster. They keep
			// asking for votes and get none, and they see none of its tasks.
			outsider := leader
			strangers := pki.NewCA(t, "strangers")
			for who, change := range map[string]func(*config.Config){
				"with a certificate of another CA": func(cfg *config.Config) {
					strict(outsider)(cfg)
					certs.issue(outsider, strangers)
				},
				"without TLS": layout,
			} {
				outsider.stop()
				refused := raftConnections(t, "accepted", "failed")
				c.start(outsider, current, change)
				wait.Until(t, 20*time.Second, "a node "+who+" to be refused", func() bool { return raftConnections(t, "accepted", "failed") >= refused+5 })
				id := create(t, "next to a node "+who, left...)
				waitHas(t, id, left...)
				if _, leaderAddr := outsider.app.RaftGroups[0].LeaderInfo(); leaderAddr != "" || has(t, outsider, id) {
					t.Errorf("a node %s follows the leader at %q", who, leaderAddr)
				}
			}
			c.restart(outsider, current, strict(outsider))
			waitHas(t, create(t, "with its certificate again", c.nodes...), c.nodes...)
		})
	}
}

// A certificate expires while the cluster runs. The node that holds it cannot
// open or accept a connection any more, and the metric says since when. A new
// certificate on disk repairs it, and no process is restarted.
func TestACertificateThatExpiresWhileTheClusterRuns(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	certs := newClusterCerts(t)
	for _, i := range []int{1, 2, 0} {
		c.start(c.nodes[i], current, certs.mode(c.nodes[i], config.RaftTLSStrict, false))
	}
	waitHas(t, create(t, "on the new cluster", c.nodes...), c.nodes...)
	first, second, expiring := c.nodes[0], c.nodes[1], c.nodes[2]
	certs.expire(expiring, "tls.raft")

	// Connections that are open stay open. This closes the ones to the second
	// node, and then the first one leaves the other two to themselves.
	c.restart(second, current, certs.mode(second, config.RaftTLSStrict, false))
	waitHas(t, create(t, "by the two nodes with a valid certificate", first, second), first, second)
	first.stop()
	failed := raftConnections(t, "accepted", "failed") + raftConnections(t, "dialed", "failed")
	wait.Until(t, 20*time.Second, "connections that fail", func() bool {
		return raftConnections(t, "accepted", "failed")+raftConnections(t, "dialed", "failed") >= failed+5
	})
	if id, _ := tryCreate(http.DefaultClient, second); id != "" {
		t.Fatalf("two nodes that cannot connect acknowledged task %s", id)
	}

	process := expiring.app
	certs.renew(expiring, "tls.raft")
	waitHas(t, create(t, "with the new certificate", second, expiring), second, expiring)
	if expiring.app != process {
		t.Fatal("the node was restarted")
	}
	c.start(first, current, certs.mode(first, config.RaftTLSStrict, false))
	waitHas(t, create(t, "by all three nodes", c.nodes...), c.nodes...)
}

// With client certificates required on the HTTP listener, the two clients
// inside the server get in with the certificate of their node: the one that
// asks the peers which versions they support and the one that forwards writes
// to the leader. When that certificate expires, a write that the node cannot
// forward is refused as one that was not carried out, and a new certificate on
// disk is all it takes to forward again.
func TestTheNodesOfAClusterCallEachOtherOverTLS(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newVersionCluster(t)
	certs := newClusterCerts(t)
	listeners := make(map[*versionNode]*atomic.Pointer[tls.Config])
	for _, n := range c.nodes {
		listener := new(atomic.Pointer[tls.Config])
		listeners[n] = listener
		n.server.Close()
		n.server = httptest.NewUnstartedServer(n)
		n.server.Config.ErrorLog = log.New(io.Discard, "", 0)
		n.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if running := listener.Load(); running != nil {
				return running.GetConfigForClient(hello)
			}
			return nil, errors.New("the node has not started")
		}}
		n.server.StartTLS()
		c.httpPeers[n.id] = n.server.URL
	}
	for _, i := range []int{1, 2, 0} {
		n := c.nodes[i]
		files := certs.issue(n, certs.ca)
		c.start(n, current, func(cfg *config.Config) {
			cfg.TLS.HTTP = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "require"}
			cfg.Raft.PeerHTTPCAFile = files.CA
			lastingLead(cfg)
		})
		listeners[n].Store(n.app.HTTPTLS)
	}
	c.waitVersion(clusterversion.Build().Max)

	leader := c.nodes[slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n.app.RaftGroups[0].IsLeader() })]
	// Every write that is forwarded has to open a connection.
	leader.server.Config.SetKeepAlivesEnabled(false)
	started := time.Now()
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: certs.ca.Pool(), Certificates: []tls.Certificate{certs.ca.Issue(t, "producer").TLS(t)},
		Time: func() time.Time { return started }, // so it goes on calling a node whose certificate expires
	}}}
	t.Cleanup(client.CloseIdleConnections)
	expect := func(n *versionNode, want int, when string) {
		t.Helper()
		if _, status := tryCreate(client, n); status != want {
			t.Errorf("a write through %s %s was answered with %d, want %d", n.id, when, status, want)
		}
	}
	for _, n := range c.nodes {
		expect(n, http.StatusAccepted, "on the new cluster")
	}

	follower := c.without(leader)[0]
	certs.expire(follower, "tls.http")
	expect(follower, http.StatusServiceUnavailable, "with an expired certificate")
	expect(leader, http.StatusAccepted, "while a follower has an expired certificate")
	certs.renew(follower, "tls.http")
	expect(follower, http.StatusAccepted, "with the new certificate")
}

// A Raft port that takes peers in plaintext stops the start, unless nobody else
// can reach it or the operator has said that it is meant to be so. v0.8.0 logged
// codeq_raft_plaintext and went on. The permissive mode is still announced at
// every start.
func TestAnOpenRaftPortIsRefusedOrAnnounced(t *testing.T) {
	with := config.TLSListenerConfig{CertFile: "c", KeyFile: "k", ClientCAFile: "ca"}
	for name, tc := range map[string]struct {
		raft    config.RaftConfig
		tls     config.TLSRaftConfig
		refused bool
		logged  string
	}{
		"without Raft":           {raft: config.RaftConfig{BindAddr: ":7000"}},
		"every interface":        {raft: config.RaftConfig{Enabled: true, BindAddr: ":7000"}, refused: true},
		"a wildcard":             {raft: config.RaftConfig{Enabled: true, BindAddr: "[::]:7000"}, refused: true},
		"one interface":          {raft: config.RaftConfig{Enabled: true, BindAddr: "10.0.0.7:7000"}, refused: true},
		"a name":                 {raft: config.RaftConfig{Enabled: true, BindAddr: "codeq-0.codeq:7000"}, refused: true},
		"loopback":               {raft: config.RaftConfig{Enabled: true, BindAddr: "127.0.0.2:7000"}},
		"loopback over IPv6":     {raft: config.RaftConfig{Enabled: true, BindAddr: "[::1]:7000"}},
		"loopback by name":       {raft: config.RaftConfig{Enabled: true, BindAddr: "localhost:7000"}},
		"allowed":                {raft: config.RaftConfig{Enabled: true, BindAddr: ":7000", AllowInsecure: true}},
		"strict":                 {raft: config.RaftConfig{Enabled: true, BindAddr: ":7000"}, tls: config.TLSRaftConfig{TLSListenerConfig: with, Mode: "strict"}},
		"permissive":             {raft: config.RaftConfig{Enabled: true, BindAddr: ":7000"}, tls: config.TLSRaftConfig{TLSListenerConfig: with, Mode: "permissive"}, logged: "codeq_raft_tls_permissive"},
		"permissive and allowed": {raft: config.RaftConfig{Enabled: true, BindAddr: ":7000", AllowInsecure: true}, tls: config.TLSRaftConfig{TLSListenerConfig: with, Mode: "permissive"}, logged: "codeq_raft_tls_permissive"},
	} {
		var log bytes.Buffer
		cfg := &config.Config{Raft: tc.raft, TLS: config.TLSConfig{Raft: tc.tls}}
		err := checkOpenRaft(slog.New(slog.NewJSONHandler(&log, nil)), cfg)
		var refusal *config.ValueError
		if errors.As(err, &refusal) != tc.refused || err != nil && (refusal == nil || refusal.Key != "raft.allowInsecure" || !strings.Contains(refusal.Problem, tc.raft.BindAddr)) {
			t.Errorf("%s: the error is %v, want one about raft.allowInsecure and the address: %v", name, err, tc.refused)
		}
		want := 0
		if tc.logged != "" {
			want = 1
		}
		if got := log.String(); strings.Count(got, "\n") != want || !strings.Contains(got, `"level":"WARN"`) && want > 0 || !strings.Contains(got, tc.logged) {
			t.Errorf("%s: logged %q, want %q", name, got, tc.logged)
		}
	}
}
