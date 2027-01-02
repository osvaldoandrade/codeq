package cluster

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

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
func (r *clusterCerts) issue(n *suite.Member, ca *pki.CA, changes ...pki.Change) pki.Files {
	r.t.Helper()
	if r.dirs[n.ID] == "" {
		r.dirs[n.ID] = r.t.TempDir()
	}
	return pki.Write(r.t, r.dirs[n.ID], ca.Issue(r.t, n.ID, changes...), ca)
}

// certificateExpiry returns when the certificate of a listener of a node expires.
func certificateExpiry(n *suite.Member, listener string) time.Time {
	const name = "codeq_tls_certificate_expiry_timestamp_seconds"
	return time.Unix(int64(n.Metrics(name).Total(name, map[string]string{"setting": listener + ".certFile"})), 0)
}

// expire gives a running node a certificate that is valid for a few seconds,
// for the listener that reads the files of the node, and returns once they are
// over.
func (r *clusterCerts) expire(n *suite.Member, listener string) {
	r.t.Helper()
	started := time.Now()
	for taken := false; !taken; {
		// A machine that is busy for longer than the certificate is valid finds
		// it expired and does not take it, so there may have to be another one.
		if time.Since(started) > time.Minute {
			r.t.Fatalf("%s does not take a certificate that expires soon", n.ID)
		}
		until := time.Now().Add(3 * time.Second).Truncate(time.Second)
		r.issue(n, r.ca, pki.Valid(time.Now().Add(-time.Hour), until))
		taken = wait.Poll(time.Until(until), func() bool { return certificateExpiry(n, listener).Equal(until) })
	}
	wait.Until(r.t, suite.Patience, "the certificate to expire", func() bool { return time.Now().After(certificateExpiry(n, listener)) })
}

// renew gives a running node a certificate that is valid again.
func (r *clusterCerts) renew(n *suite.Member, listener string) {
	r.t.Helper()
	until := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	r.issue(n, r.ca, pki.Valid(time.Now().Add(-time.Hour), until))
	wait.Until(r.t, suite.Patience, "the new certificate in the metric", func() bool { return certificateExpiry(n, listener).Equal(until) })
}

// mode returns the change that makes a node use its certificate for Raft.
func (r *clusterCerts) mode(n *suite.Member, mode string, dialTLS bool, changes ...func(*node.Settings)) func(*node.Settings) {
	files := r.issue(n, r.ca)
	return func(cfg *node.Settings) {
		cfg.TLS.Raft = node.TLSRaft{
			TLSListener: node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA},
			Mode:        mode, DialTLS: dialTLS,
		}
		for _, change := range changes {
			change(cfg)
		}
	}
}

// tryCreate creates a task through one node. It returns the ID of the task, or
// "" when it was not acknowledged, and the status of the answer, 0 when there
// was none. It can be called from any goroutine.
func tryCreate(client *http.Client, n *suite.Member) (id string, status int) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, n.URL()+"/v1/codeq/tasks",
		strings.NewReader(`{"command":"`+"GENERATE_MASTER"+`","payload":{"n":1}}`))
	if err != nil {
		return "", 0
	}
	req.Header.Set("Authorization", "Bearer dev-token")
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
func create(t *testing.T, what string, nodes ...*suite.Member) (id string) {
	t.Helper()
	wait.Until(t, suite.Patience, "a write "+what, func() bool {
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
func has(t *testing.T, n *suite.Member, id string) bool {
	t.Helper()
	status, _ := suite.DoJSON(t, context.Background(), http.MethodGet, n.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil)
	return status == http.StatusOK
}

func waitHas(t *testing.T, id string, nodes ...*suite.Member) {
	t.Helper()
	for _, n := range nodes {
		wait.Until(t, suite.Patience, n.ID+" to have task "+id, func() bool { return has(t, n, id) })
	}
}

// without returns the nodes other than n.
func without(c *suite.Cluster, n *suite.Member) []*suite.Member {
	return slices.DeleteFunc(slices.Clone(c.Nodes), func(other *suite.Member) bool { return other == n })
}

// load creates tasks one after the other, through each node in turn, for as
// long as the test runs, and remembers those the cluster acknowledged.
type load struct {
	mu    sync.Mutex
	acked []string
}

func startLoad(t *testing.T, c *suite.Cluster) (l *load, stop func() []string) {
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
			if id, _ := tryCreate(client, c.Nodes[i%len(c.Nodes)]); id != "" {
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

// raftConnections sums codeq_raft_connections_total of some nodes. Each counts since its
// start.
func raftConnections(direction, outcome string, nodes ...*suite.Member) (sum float64) {
	const name = "codeq_raft_connections_total"
	for _, n := range nodes {
		sum += n.Metrics(name).Total(name, map[string]string{"direction": direction, "outcome": outcome})
	}
	return sum
}

// A cluster in production moves from plaintext to strict TLS through three
// rolling restarts while clients write to it. There is a quorum at every
// moment, whichever two nodes are up and whatever their modes are, and no
// acknowledged task is lost.
func TestARunningClusterMovesFromPlaintextToStrictTLS(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	certs := newClusterCerts(t)
	for _, i := range []int{1, 2, 0} { // the peers listen before node-1 bootstraps
		c.Start(c.Nodes[i], nil)
	}
	c.WaitFormed() // a node that still asks the others who they are takes no part before they have answered
	create(t, "in plaintext", c.Nodes...)
	traffic, stop := startLoad(t, c)

	for _, step := range []struct {
		name, mode string
		dialTLS    bool
		// encrypts is whether the nodes that have restarted dial with TLS.
		encrypts bool
	}{
		{"accept TLS", "permissive", false, false},
		{"dial TLS", "permissive", true, true},
		{"require TLS", "strict", false, true},
	} {
		for _, n := range c.Nodes {
			label := step.name + " on " + n.ID
			n.Stop()
			before := traffic.count()
			wait.Until(t, suite.Patience, "writes while it restarts to "+label, func() bool { return traffic.count() >= before+3 })
			c.Start(n, certs.mode(n, step.mode, step.dialTLS))
			// What an operator waits for before the next node: this one follows.
			waitHas(t, create(t, "after the restart to "+label, c.Nodes...), n)
		}
		if got := raftConnections("dialed", "tls", c.Nodes...) > 0; got != step.encrypts {
			t.Errorf("connections were dialed with TLS in the step %q = %v, want %v", step.name, got, step.encrypts)
		}
	}

	acked := stop()
	t.Logf("%d tasks acknowledged during the switch", len(acked))
	for _, n := range c.Nodes {
		waitHas(t, acked[len(acked)-1], n)
		for _, id := range acked {
			if !has(t, n, id) {
				t.Errorf("%s lost task %s, which was acknowledged", n.ID, id)
			}
		}
	}

	// Nobody speaks plaintext any more, not even to a node that comes back.
	others := c.Nodes[1:]
	accepted, dialed := raftConnections("accepted", "plaintext", others...), raftConnections("dialed", "plaintext", others...)
	encrypted := raftConnections("accepted", "tls", others...)
	c.Restart(c.Nodes[0], certs.mode(c.Nodes[0], "strict", false))
	waitHas(t, create(t, "in strict mode", c.Nodes...), c.Nodes...)
	if a, d := raftConnections("accepted", "plaintext", c.Nodes...), raftConnections("dialed", "plaintext", c.Nodes...); a != accepted || d != dialed {
		t.Errorf("%v plaintext connections accepted and %v dialed in strict mode, want none", a-accepted, d-dialed)
	}
	if raftConnections("accepted", "tls", c.Nodes...) == encrypted {
		t.Error("the restarted node came back without a TLS connection")
	}
}

// With certificates required the cluster replicates, fails over and takes a
// node back, on the listener that the shards share and on one per shard. What
// shows no certificate of the cluster does not get in, and does not disturb it.
func TestAClusterThatRequiresCertificates(t *testing.T) {
	node.Parallel(t)
	for name, layout := range map[string]func(*node.Settings){
		"shared listener": func(cfg *node.Settings) {
			cfg.PersistenceConfig = suite.Storage(suite.PathOf(t, cfg), 2, false)
		},
		"own listener": func(cfg *node.Settings) { cfg.Raft.MuxEnabled = false },
	} {
		t.Run(name, func(t *testing.T) {
			c := suite.NewCluster(t)
			certs := newClusterCerts(t)
			strict := func(n *suite.Member) func(*node.Settings) {
				return certs.mode(n, "strict", false, layout)
			}
			for _, i := range []int{1, 2, 0} {
				c.Start(c.Nodes[i], strict(c.Nodes[i]))
			}
			c.WaitFormed()
			waitHas(t, create(t, "on the new cluster", c.Nodes...), c.Nodes...)

			// The node that leads the first shard goes away and comes back.
			var leader *suite.Member
			wait.Until(t, suite.Patience, "a leader of the first shard", func() bool {
				i := slices.IndexFunc(c.Nodes, func(n *suite.Member) bool { return n.Running() && n.Leads(0) })
				if i >= 0 {
					leader = c.Nodes[i]
				}
				return i >= 0
			})
			leader.Stop()
			left := without(c, leader)
			waitHas(t, create(t, "after the leader has gone", left...), left...)
			c.Start(leader, strict(leader))
			waitHas(t, create(t, "with the old leader back", c.Nodes...), c.Nodes...)

			// In its place come nodes that are not of the cluster. They keep
			// asking for votes and get none, and they see none of its tasks.
			outsider := leader
			strangers := pki.NewCA(t, "strangers")
			for who, change := range map[string]func(*node.Settings){
				"with a certificate of another CA": func(cfg *node.Settings) {
					strict(outsider)(cfg)
					certs.issue(outsider, strangers)
				},
				"without TLS": layout,
			} {
				outsider.Stop()
				refused := raftConnections("accepted", "failed", left...)
				c.Start(outsider, change)
				wait.Until(t, suite.Patience, "a node "+who+" to be refused", func() bool { return raftConnections("accepted", "failed", left...) >= refused+5 })
				id := create(t, "next to a node "+who, left...)
				waitHas(t, id, left...)
				if _, leaderAddr := outsider.Groups()[0].LeaderInfo(); leaderAddr != "" || has(t, outsider, id) {
					t.Errorf("a node %s follows the leader at %q", who, leaderAddr)
				}
			}
			c.Restart(outsider, strict(outsider))
			waitHas(t, create(t, "with its certificate again", c.Nodes...), c.Nodes...)
		})
	}
}

// A certificate expires while the cluster runs. The node that holds it cannot
// open or accept a connection any more, and the metric says since when. A new
// certificate on disk repairs it, and no process is restarted.
func TestACertificateThatExpiresWhileTheClusterRuns(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	certs := newClusterCerts(t)
	for _, i := range []int{1, 2, 0} {
		c.Start(c.Nodes[i], certs.mode(c.Nodes[i], "strict", false))
	}
	waitHas(t, create(t, "on the new cluster", c.Nodes...), c.Nodes...)
	first, second, expiring := c.Nodes[0], c.Nodes[1], c.Nodes[2]
	certs.expire(expiring, "tls.raft")

	// Connections that are open stay open. This closes the ones to the second
	// node, and then the first one leaves the other two to themselves.
	c.Restart(second, certs.mode(second, "strict", false))
	waitHas(t, create(t, "by the two nodes with a valid certificate", first, second), first, second)
	first.Stop()
	fails := func() float64 {
		return raftConnections("accepted", "failed", second, expiring) + raftConnections("dialed", "failed", second, expiring)
	}
	failed := fails()
	wait.Until(t, suite.Patience, "connections that fail", func() bool { return fails() >= failed+5 })
	if id, _ := tryCreate(http.DefaultClient, second); id != "" {
		t.Fatalf("two nodes that cannot connect acknowledged task %s", id)
	}

	certs.renew(expiring, "tls.raft")
	waitHas(t, create(t, "with the new certificate", second, expiring), second, expiring)
	c.Start(first, certs.mode(first, "strict", false))
	waitHas(t, create(t, "by all three nodes", c.Nodes...), c.Nodes...)
}

// relay passes connections on to an address, and can end the ones it has.
type relay struct {
	listener net.Listener

	mu   sync.Mutex
	open []net.Conn
}

func startRelay(t *testing.T, to string) *relay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{listener: listener}
	t.Cleanup(func() { _ = listener.Close(); r.cut() })
	go func() {
		for {
			from, err := listener.Accept()
			if err != nil {
				return
			}
			target, err := net.Dial("tcp", to)
			if err != nil {
				_ = from.Close()
				continue
			}
			r.mu.Lock()
			r.open = append(r.open, from, target)
			r.mu.Unlock()
			pass := func(to, from net.Conn) {
				_, _ = io.Copy(to, from)
				_ = errors.Join(to.Close(), from.Close())
			}
			go pass(target, from)
			go pass(from, target)
		}
	}()
	return r
}

// cut ends the connections that are open.
func (r *relay) cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.open {
		_ = conn.Close()
	}
	r.open = nil
}

// With client certificates required on the HTTP listener, the two clients
// inside the server get in with the certificate of their node: the one that
// asks the peers which versions they support and the one that forwards writes
// to the leader. When that certificate expires, a write that the node cannot
// forward is refused as one that was not carried out, and a new certificate on
// disk is all it takes to forward again.
func TestTheNodesOfAClusterCallEachOtherOverTLS(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	certs := newClusterCerts(t)
	started := time.Now()
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: certs.ca.Pool(), Certificates: []tls.Certificate{certs.ca.Issue(t, "producer").TLS(t)},
		Time: func() time.Time { return started }, // so it goes on calling a node whose certificate expires
	}}}
	t.Cleanup(client.CloseIdleConnections)
	relays := map[string]*relay{}
	for _, n := range c.Nodes {
		n.Client = client
		relays[n.ID] = startRelay(t, n.Address)
		c.HTTPPeers[n.ID] = "https://" + relays[n.ID].listener.Addr().String()
	}
	for _, i := range []int{1, 2, 0} {
		n := c.Nodes[i]
		files := certs.issue(n, certs.ca)
		c.Start(n, func(cfg *node.Settings) {
			cfg.TLS.HTTP = node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "require"}
			cfg.Raft.PeerHTTPCAFile = files.CA
			lastingLead(cfg)
		})
	}
	c.WaitFormed()

	var leader *suite.Member
	wait.Until(t, suite.Patience, "a leader", func() bool {
		i := slices.IndexFunc(c.Nodes, func(n *suite.Member) bool { return n.Leads(0) })
		if i >= 0 {
			leader = c.Nodes[i]
		}
		return i >= 0
	})
	expect := func(n *suite.Member, want int, when string) {
		t.Helper()
		relays[leader.ID].cut() // so a write that is forwarded has to open a connection
		if _, status := tryCreate(client, n); status != want {
			t.Errorf("a write through %s %s was answered with %d, want %d", n.ID, when, status, want)
		}
	}
	for _, n := range c.Nodes {
		expect(n, http.StatusAccepted, "on the new cluster")
	}

	follower := without(c, leader)[0]
	certs.expire(follower, "tls.http")
	expect(follower, http.StatusServiceUnavailable, "with an expired certificate")
	expect(leader, http.StatusAccepted, "while a follower has an expired certificate")
	certs.renew(follower, "tls.http")
	expect(follower, http.StatusAccepted, "with the new certificate")
}
