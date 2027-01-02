//go:build chaos && unix

package chaos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
)

// Identities the nodes are configured with. Each worker has its own token,
// so the server can tell the workers apart when it checks who holds a lease.
const (
	tenant        = "chaos"
	producerToken = "chaos-producer-token"
	workerCount   = 4

	// Raft timing. The defaults (one second) would spend most of a short
	// scenario waiting for elections; these still leave room for a busy
	// two-core machine.
	raftHeartbeatMS   = 300
	raftElectionMS    = 300
	raftLeaderLeaseMS = 300
	raftCommitMS      = 20

	startTimeout = 30 * time.Second
	stopTimeout  = 20 * time.Second
)

func workerName(i int) string  { return "worker-" + strconv.Itoa(i+1) }
func workerToken(i int) string { return "chaos-worker-token-" + strconv.Itoa(i+1) }

// errExited marks a node process that ended without the harness ending it.
var errExited = errors.New("process ended")

// link is the directed connection path from one node to another.
type link struct{ from, to string }

// node is one server process and what the harness needs to start it again.
type node struct {
	id       string
	binary   string
	dir      string
	httpPort int
	raftAddr string
	// workerStream and producerStream are the addresses of its gRPC listeners, when
	// the cluster has any.
	workerStream, producerStream string

	env []string
	log *os.File
	// volume is the mount point of the volume that holds the data directory,
	// when the node has one to itself.
	volume string

	mu       sync.Mutex
	cmd      *exec.Cmd
	exited   chan struct{}
	stopping bool
	paused   bool
	crash    error
	// mayEnd says that the harness has done something that a node may answer
	// by ending its process, as a full volume: such an end is no crash.
	mayEnd bool
}

func (n *node) url() string { return "http://127.0.0.1:" + strconv.Itoa(n.httpPort) }

// data is the data directory of the node.
func (n *node) data() string {
	if n.volume != "" {
		return filepath.Join(n.volume, "data")
	}
	return filepath.Join(n.dir, "data")
}

// mark writes a line into the node's log, so a fault can be found next to
// what the node logged around it.
func (n *node) mark(format string, args ...any) {
	fmt.Fprintf(n.log, "=== chaos %s: %s\n", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...))
}

func (n *node) start() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cmd != nil {
		return fmt.Errorf("%s is already running", n.id)
	}
	cmd := exec.Command(n.binary)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = n.env, n.dir, n.log, n.log
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", n.id, err)
	}
	// The watchdog reads this file; it exists only while the process runs.
	pidFile := filepath.Join(n.dir, pidFileName)
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("start %s: %w", n.id, err)
	}
	exited := make(chan struct{})
	n.cmd, n.exited, n.stopping, n.paused = cmd, exited, false, false
	go func() {
		err := cmd.Wait()
		_ = os.Remove(pidFile)
		n.mu.Lock()
		if n.cmd == cmd {
			n.cmd = nil
			if !n.stopping && !n.mayEnd {
				n.crash = fmt.Errorf("%s exited on its own: %w", n.id, errors.Join(errExited, err))
			}
		}
		n.mu.Unlock()
		close(exited)
	}()
	return nil
}

// signal sends sig to the process and returns the channel closed at its exit.
func (n *node) signal(sig syscall.Signal, stopping bool) (<-chan struct{}, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cmd == nil {
		return nil, fmt.Errorf("%s is not running", n.id)
	}
	n.stopping = n.stopping || stopping
	if err := n.cmd.Process.Signal(sig); err != nil {
		return nil, fmt.Errorf("signal %s with %s: %w", n.id, sig, err)
	}
	if sig == syscall.SIGSTOP || sig == syscall.SIGCONT {
		n.paused = sig == syscall.SIGSTOP
	}
	return n.exited, nil
}

func (n *node) running() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cmd != nil
}

// serving reports whether the process runs and is not paused.
func (n *node) serving() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cmd != nil && !n.paused
}

func (n *node) crashed() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.crash
}

const (
	pidFileName = "pid"
	// serverName is the file name of the binary every node runs.
	serverName = "codeq-server"
)

// watchdogScript waits for the process $1 to end and then kills every node
// that left a pid file under $2, if that pid still runs the server.
const watchdogScript = `
while kill -0 "$1" 2>/dev/null; do sleep 1; done
for f in "$2"/*/` + pidFileName + `; do
  [ -f "$f" ] || continue
  pid=$(cat "$f")
  case "$(ps -p "$pid" -o comm= 2>/dev/null)" in
    *` + serverName + `*) kill -9 "$pid" 2>/dev/null ;;
  esac
done
`

// startWatchdog starts a shell that outlives the test process. A test that
// runs into its timeout ends without any cleanup; without the watchdog its
// three servers would keep running, and keep their ports.
func startWatchdog(dir string) (*exec.Cmd, error) {
	cmd := exec.Command("/bin/sh", "-c", watchdogScript, "codeq-chaos-watchdog", strconv.Itoa(os.Getpid()), dir)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start watchdog: %w", err)
	}
	return cmd, nil
}

// Cluster is three server processes and the proxies between them. Every
// node reaches every other node's Raft listener and HTTP listener only
// through a Proxy the cluster owns.
type Cluster struct {
	ids   []string
	nodes map[string]*node
	raft  map[link]*Proxy
	http  map[link]*Proxy
	env   *environment
	ctl   *http.Client
	logf  func(format string, args ...any)
	// watchdog kills the nodes if the test process dies before Close.
	watchdog *exec.Cmd
	// shards is how many shards every node has, as far as the harness set it.
	shards int
	// delay is what every link adds in each direction when nothing is
	// wrong with it. Loopback has no latency at all, which no real
	// network has, and which hides every window that only opens while a
	// message is on its way.
	delay time.Duration
}

// clusterSpec says what the nodes of a cluster run when it starts.
type clusterSpec struct {
	// binary is the server every node runs.
	binary string
	// env is added to what the harness configures on every node, and wins.
	env []string
	// shards is how many shards every node has. Zero leaves it to the server,
	// which then has one.
	shards int
	// volumes are the mount points of one small volume for each node. A node
	// keeps its data directory there, and the harness can fill it.
	volumes []string
	// streams gives every node a listener for workers and one for producers.
	streams bool
}

// startCluster starts three nodes under dir, each with its own data
// directory and log file, and waits until one of them leads and the cluster
// has its ID.
func startCluster(spec clusterSpec, dir string, env *environment, delay time.Duration, logf func(string, ...any)) (*Cluster, error) {
	c := &Cluster{
		ids:   []string{"n1", "n2", "n3"},
		nodes: map[string]*node{},
		raft:  map[link]*Proxy{},
		http:  map[link]*Proxy{},
		env:   env,
		ctl:   env.client(),
		logf:  logf,
		delay: delay,

		shards: spec.shards,
	}
	if err := c.layout(spec, dir); err != nil {
		c.Close()
		return nil, err
	}
	watchdog, err := startWatchdog(dir)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.watchdog = watchdog
	for _, id := range c.ids {
		if err := c.nodes[id].start(); err != nil {
			c.Close()
			return nil, err
		}
	}
	for _, id := range c.ids {
		if err := c.waitReady(id, startTimeout); err != nil {
			c.Close()
			return nil, err
		}
	}
	leader, err := c.WaitLeader(startTimeout)
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := c.waitFormed(startTimeout); err != nil {
		c.Close()
		return nil, err
	}
	if err := c.checkLinksInUse(leader); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// layout picks the ports, creates the proxies and writes each node's
// environment.
func (c *Cluster) layout(spec clusterSpec, dir string) error {
	free, err := ports.Free(2 * len(c.ids))
	if err != nil {
		return err
	}
	for i, id := range c.ids {
		nodeDir := filepath.Join(dir, id)
		if err := os.MkdirAll(nodeDir, 0o755); err != nil {
			return err
		}
		logFile, err := os.OpenFile(filepath.Join(nodeDir, "node.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		n := &node{
			id: id, binary: spec.binary, dir: nodeDir, log: logFile,
			httpPort: free[2*i], raftAddr: "127.0.0.1:" + strconv.Itoa(free[2*i+1]),
		}
		c.nodes[id] = n
		if len(spec.volumes) > 0 {
			n.volume = spec.volumes[i]
			if err := emptyVolume(n.volume); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(n.data(), 0o755); err != nil {
			return err
		}
	}
	for _, from := range c.ids {
		for _, to := range c.ids {
			if from == to {
				continue
			}
			l := link{from, to}
			if c.raft[l], err = NewProxy(c.nodes[to].raftAddr); err != nil {
				return err
			}
			if c.http[l], err = NewProxy("127.0.0.1:" + strconv.Itoa(c.nodes[to].httpPort)); err != nil {
				return err
			}
			for _, p := range []*Proxy{c.raft[l], c.http[l]} {
				p.SetLatency(Up, c.delay)
				p.SetLatency(Down, c.delay)
			}
		}
	}
	for _, id := range c.ids {
		c.nodes[id].env = append(c.environment(id, spec.shards), spec.env...)
	}
	if spec.streams {
		return c.listenForStreams()
	}
	return nil
}

// environment is the whole configuration of one node. Nothing is inherited
// from the caller except the variables a process needs to run at all.
func (c *Cluster) environment(id string, shards int) []string {
	n := c.nodes[id]
	store := map[string]any{"path": n.data(), "fsyncOnCommit": true}
	if shards > 0 {
		store["numShards"] = shards
	}
	var peers, dial, peerHTTP []string
	for _, other := range c.ids {
		peers = append(peers, other+"="+c.nodes[other].raftAddr)
		if other == id {
			peerHTTP = append(peerHTTP, other+"="+n.url())
			continue
		}
		dial = append(dial, other+"="+c.raft[link{id, other}].Addr())
		peerHTTP = append(peerHTTP, other+"=http://"+c.http[link{id, other}].Addr())
	}
	workerScopes := []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"}
	workers := make([]map[string]any, workerCount)
	for i := range workers {
		workers[i] = map[string]any{"type": "static", "config": map[string]any{
			"token": workerToken(i), "subject": workerName(i), "raw": map[string]any{"tid": tenant},
			"scopes": workerScopes, "eventTypes": []string{"*"},
		}}
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"GOTRACEBACK=all",
		"GORACE=halt_on_error=1",
		"PORT=" + strconv.Itoa(n.httpPort),
		"PERSISTENCE_PROVIDER=pebble",
		"PERSISTENCE_CONFIG=" + mustJSON(store),
		"PRODUCER_AUTH_PROVIDER=static",
		"PRODUCER_AUTH_CONFIG=" + mustJSON(map[string]any{
			"token": producerToken, "subject": "chaos-producer", "email": "chaos@codeq.local",
			"raw": map[string]any{"role": "ADMIN", "tid": tenant}, "eventTypes": []string{"*"}, "scopes": []string{"codeq:admin", "codeq:operator"},
		}),
		"WORKER_AUTH_PROVIDER=multi",
		"WORKER_AUTH_CONFIG=" + mustJSON(map[string]any{"providers": workers}),
		"RAFT_ENABLED=true",
		"RAFT_SELF_ID=" + id,
		"RAFT_BIND_ADDR=" + n.raftAddr,
		"RAFT_BOOTSTRAP=" + strconv.FormatBool(id == c.ids[0]),
		"RAFT_MUX_ENABLED=true",
		"RAFT_PEERS=" + strings.Join(peers, ","),
		"RAFT_PEER_DIAL_ADDRS=" + strings.Join(dial, ","),
		"RAFT_PEER_HTTP_ADDRS=" + strings.Join(peerHTTP, ","),
		"RAFT_HEARTBEAT_MS=" + strconv.Itoa(raftHeartbeatMS),
		"RAFT_ELECTION_MS=" + strconv.Itoa(raftElectionMS),
		"RAFT_LEADER_LEASE_MS=" + strconv.Itoa(raftLeaderLeaseMS),
		"RAFT_COMMIT_MS=" + strconv.Itoa(raftCommitMS),
		// A lease that expires comes back after one second instead of a
		// backoff that grows to minutes.
		"BACKOFF_POLICY=fixed",
		"BACKOFF_BASE_SECONDS=1",
		"BACKOFF_MAX_SECONDS=1",
		// The receiver of the callbacks is on this machine, and what it does not
		// take comes back soon.
		"WEBHOOKS_DENY_PRIVATE_NETWORKS=false",
		"RESULT_WEBHOOK_BASE_BACKOFF_SECONDS=1",
		"RESULT_WEBHOOK_MAX_BACKOFF_SECONDS=2",
		// The data volume of a developer machine or a CI runner is often
		// above the default 80% admission threshold; the harness tests
		// faults, not a full disk, and needs no 64 MiB ballast per node.
		"STORAGE_ADMISSION_MAX_USED_FRACTION=1",
		"STORAGE_RESERVE_BYTES=0",
	}
	return env
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// waitReady waits until the node answers GET /readyz with 200: its store
// answers, it knows the leader and it has caught up with it. It reports why when
// the process is gone.
func (c *Cluster) waitReady(id string, timeout time.Duration) error {
	n := c.nodes[id]
	deadline := time.Now().Add(timeout)
	for {
		if status, _, err := c.get(id, "/readyz", "", time.Second); err == nil && status == http.StatusOK {
			return nil
		}
		if err := n.crashed(); err != nil {
			return fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s was not ready (GET %s/readyz) within %s\n%s", id, n.url(), timeout, c.LogTail(id, 40))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitFormed waits until every node says that the cluster has its ID, which it
// gets once its leader has heard from every member. A backup and a change of the
// members need it.
func (c *Cluster) waitFormed(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		formed := 0
		for _, id := range c.ids {
			var said struct {
				Formed bool `json:"formed"`
			}
			if status, body, err := c.get(id, "/version", "", time.Second); err == nil && status == http.StatusOK && json.Unmarshal(body, &said) == nil && said.Formed {
				formed++
			}
		}
		if formed == len(c.ids) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the cluster did not get its ID within %s: %d of its %d nodes hold its record", timeout, formed, len(c.ids))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// get performs one GET against a node and returns the status and the body.
func (c *Cluster) get(id, path, token string, timeout time.Duration) (int, []byte, error) {
	c.env.throttle()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.nodes[id].url()+path, nil)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.ctl.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

// leaders returns the nodes among ids that lead with a quorum right now:
// /readyz/raft answers 200 only on a leader its peers have just confirmed.
func (c *Cluster) leaders(ids []string) []string {
	var (
		mu  sync.Mutex
		out []string
		wg  sync.WaitGroup
	)
	for _, id := range ids {
		if !c.nodes[id].serving() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status, _, err := c.get(id, "/readyz/raft", "", 3*time.Second); err == nil && status == http.StatusOK {
				mu.Lock()
				out = append(out, id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Strings(out)
	return out
}

// WaitLeader waits until exactly one node leads with a quorum.
func (c *Cluster) WaitLeader(timeout time.Duration) (string, error) {
	return c.WaitLeaderAmong(c.ids, timeout)
}

// WaitLeaderAmong waits until exactly one of ids leads with a quorum.
func (c *Cluster) WaitLeaderAmong(ids []string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		if found := c.leaders(ids); len(found) == 1 {
			return found[0], nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no leader among %v within %s", ids, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Others returns every node except the given ones.
func (c *Cluster) Others(except ...string) []string {
	var out []string
	for _, id := range c.ids {
		skip := false
		for _, e := range except {
			skip = skip || e == id
		}
		if !skip {
			out = append(out, id)
		}
	}
	return out
}

// checkLinksInUse fails unless the leader replicates through the harness's
// proxies. If a node dialed its peers directly, a cut would cut nothing and
// every partition scenario would pass without testing anything.
func (c *Cluster) checkLinksInUse(leader string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		idle := ""
		for _, follower := range c.Others(leader) {
			if c.raft[link{leader, follower}].Stats().Up == 0 {
				idle = leader + "->" + follower
			}
		}
		if idle == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the Raft link %s carried no byte: the nodes do not dial their peers through the harness", idle)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Kill ends a node with SIGKILL: no shutdown code runs.
func (c *Cluster) Kill(id string) error {
	n := c.nodes[id]
	n.mark("kill")
	exited, err := n.signal(syscall.SIGKILL, true)
	if err != nil {
		return err
	}
	return waitExit(id, exited)
}

// Stop asks a node to shut down with SIGTERM, as a rolling restart would, and
// kills it only if it does not exit in time.
func (c *Cluster) Stop(id string) error {
	n := c.nodes[id]
	n.mark("stop")
	exited, err := n.signal(syscall.SIGTERM, true)
	if err != nil {
		return err
	}
	select {
	case <-exited:
		return nil
	case <-time.After(stopTimeout):
		c.logf("%s ignored SIGTERM for %s; killing it", id, stopTimeout)
		return c.Kill(id)
	}
}

// Restart starts a node that is down. It stops one that is running first.
func (c *Cluster) Restart(id string) error {
	n := c.nodes[id]
	if n.running() {
		if err := c.Stop(id); err != nil {
			return err
		}
	}
	n.mark("start")
	if err := n.start(); err != nil {
		return err
	}
	return c.waitReady(id, startTimeout)
}

// StartAndKill starts a node that is down and kills it after the given time,
// whether it is ready by then or not.
func (c *Cluster) StartAndKill(id string, after time.Duration) error {
	n := c.nodes[id]
	n.mark("start, to be killed after %s", after)
	if err := n.start(); err != nil {
		return err
	}
	time.Sleep(after)
	if err := n.crashed(); err != nil {
		return fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
	}
	return c.Kill(id)
}

// Pause stops a node's process with SIGSTOP: it keeps its sockets and its
// memory, and runs nothing.
func (c *Cluster) Pause(id string) error {
	c.nodes[id].mark("pause")
	_, err := c.nodes[id].signal(syscall.SIGSTOP, false)
	return err
}

// Resume continues a paused node with SIGCONT.
func (c *Cluster) Resume(id string) error {
	_, err := c.nodes[id].signal(syscall.SIGCONT, false)
	c.nodes[id].mark("resume")
	return err
}

func waitExit(id string, exited <-chan struct{}) error {
	select {
	case <-exited:
		return nil
	case <-time.After(stopTimeout):
		return fmt.Errorf("%s did not exit within %s of SIGKILL", id, stopTimeout)
	}
}

// drop stalls every byte from sends to. Those bytes travel in two places:
// in the requests of the connections from opens to to, and in the answers
// on the connections to opens to from.
func (c *Cluster) drop(from, to string) {
	for _, links := range []map[link]*Proxy{c.raft, c.http} {
		links[link{from, to}].Block(Up)
		links[link{to, from}].Block(Down)
	}
}

// Partition cuts every link between a node of a and a node of b, both ways.
func (c *Cluster) Partition(a, b []string) {
	for _, x := range a {
		for _, y := range b {
			c.mark("partition %s | %s", x, y)
			c.drop(x, y)
			c.drop(y, x)
		}
	}
}

// PartitionOneWay stalls what from sends to to; what to sends still arrives.
func (c *Cluster) PartitionOneWay(from, to string) {
	c.mark("partition one way %s -/-> %s", from, to)
	c.drop(from, to)
}

// Latency delays every byte from sends to by d, in place of the link's
// normal delay.
func (c *Cluster) Latency(from, to string, d time.Duration) {
	c.mark("latency %s -> %s: %s", from, to, d)
	for _, links := range []map[link]*Proxy{c.raft, c.http} {
		links[link{from, to}].SetLatency(Up, d)
		links[link{to, from}].SetLatency(Down, d)
	}
}

// Heal removes every cut and puts every link back to its normal delay.
// Stalled connections continue.
func (c *Cluster) Heal() {
	c.mark("heal")
	for _, links := range []map[link]*Proxy{c.raft, c.http} {
		for _, p := range links {
			p.Heal()
			p.SetLatency(Up, c.delay)
			p.SetLatency(Down, c.delay)
		}
	}
}

// mark writes a line into the log of every node.
func (c *Cluster) mark(format string, args ...any) {
	for _, id := range c.ids {
		c.nodes[id].mark(format, args...)
	}
}

// Crashed returns the first node that exited without the harness stopping
// it, with the end of its log.
func (c *Cluster) Crashed() error {
	for _, id := range c.ids {
		if err := c.nodes[id].crashed(); err != nil {
			return fmt.Errorf("%w\n%s", err, c.LogTail(id, 60))
		}
	}
	return nil
}

// Connections sums what the proxies carried: the connections the nodes
// opened to them and the connections they opened to the nodes.
func (c *Cluster) Connections() ProxyStats {
	var sum ProxyStats
	for _, links := range []map[link]*Proxy{c.raft, c.http} {
		for _, p := range links {
			st := p.Stats()
			sum.Accepted += st.Accepted
			sum.Dialed += st.Dialed
			sum.PortsExhausted += st.PortsExhausted
		}
	}
	return sum
}

// OutOfPorts reports whether a proxy or a node was refused a local port by
// the operating system. Nodes say so in their logs; the wording differs
// between systems ("can't assign" on macOS, "cannot assign" on Linux).
func (c *Cluster) OutOfPorts() bool {
	if c.Connections().PortsExhausted > 0 {
		return true
	}
	for _, id := range c.ids {
		if n := c.nodes[id]; n != nil {
			if data, err := os.ReadFile(filepath.Join(n.dir, "node.log")); err == nil && strings.Contains(string(data), "assign requested address") {
				return true
			}
		}
	}
	return false
}

// What a node logs when it has replaced the state of a shard with a snapshot of
// the leader, and when it refuses entries because it lacks the one before them.
// When a cluster starts each follower has one of the second for each shard;
// thousands mean that a leader and a node do not find where the node goes on.
const (
	snapshotInstalled = "raft: Installed remote snapshot"
	entriesRefused    = "raft: failed to get previous log"
)

// raftCounts returns how often each node installed a snapshot of a leader and
// how often it refused entries, as its log says, in the order of the nodes. A
// scenario that passes keeps no logs, so these figures are what is left of them.
func (c *Cluster) raftCounts() (installed, refused []int) {
	for _, id := range c.ids {
		log, err := os.ReadFile(filepath.Join(c.nodes[id].dir, "node.log"))
		if err != nil {
			c.logf("the log of %s: %v", id, err)
		}
		installed = append(installed, strings.Count(string(log), snapshotInstalled))
		refused = append(refused, strings.Count(string(log), entriesRefused))
	}
	return installed, refused
}

// LogTail returns the last lines of a node's log.
func (c *Cluster) LogTail(id string, lines int) string {
	data, err := os.ReadFile(filepath.Join(c.nodes[id].dir, "node.log"))
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return "--- last lines of " + id + "/node.log ---\n" + strings.Join(all, "\n")
}

// Close kills every node and closes every proxy. It is safe on a cluster
// that only partly started.
func (c *Cluster) Close() {
	for id, n := range c.nodes {
		if exited, err := n.signal(syscall.SIGKILL, true); err == nil {
			_ = waitExit(id, exited)
		}
		_ = n.log.Close()
		if n.volume != "" {
			// The next scenario gets the volume, and a volume in memory holds
			// what is on it until then.
			_ = emptyVolume(n.volume)
		}
	}
	for _, links := range []map[link]*Proxy{c.raft, c.http} {
		for _, p := range links {
			_ = p.Close()
		}
	}
	if c.watchdog != nil {
		_ = c.watchdog.Process.Kill()
		_ = c.watchdog.Wait()
		c.watchdog = nil
	}
	c.ctl.CloseIdleConnections()
}
