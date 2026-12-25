//go:build bench && unix

package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/internal/trial"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// A way to run the servers.
type way struct {
	name   string
	procs  int  // GOMAXPROCS, 0 for the default of Go
	slots  int  // syncs at once, 0 for any number
	aio    bool // syncs that hold no processor
	synced bool
}

type processCase struct {
	set    string
	nodes  int
	shards int
	limit  int // processors that each node may use, 0 for all of the machine
	way
}

type nodeResult struct {
	Procs     int     // GOMAXPROCS
	Leads     int     // shards
	Cores     float64 // processors it kept busy
	Throttled float64 // share of the time its limit stopped it
	GC        float64 // processors that the collector took
	Syncs     float64 // per second
	SyncMS    float64 // time of one on the disk
	QueueMS   float64 // time that one waited for a slot
	AtOnce    float64 // syncs on the disk, on average
	Full      float64 // share of the time in which there were at least as many as processors
	WaitP50US float64 // wait of a goroutine for a processor
	WaitP99US float64
	Waiting   float64 // goroutines that waited for one, on average
}

type loadResult struct {
	Set, Way, Load string
	Nodes, Shards  int
	Limit          int
	Synced         bool
	Rate           float64 // tasks per second
	P50, P99       float64 // milliseconds of a request over HTTP
	Idle           float64 // share of the processors of the machine
	Node           []nodeResult
}

func setting(name, fallback string) string { return cmp.Or(os.Getenv(name), fallback) }

func settings(name, fallback string) []string { return strings.Split(setting(name, fallback), ",") }

// TestRaftBench_Processes measures servers that run in processes of their own.
// See internal/trial.
func TestRaftBench_Processes(t *testing.T) {
	window, err := time.ParseDuration(setting("BENCH_WINDOW", "6s"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []processCase
	for _, set := range settings("BENCH_SETS", "cluster,single,small") {
		c := processCase{set: set, nodes: 3}
		procs := runtime.NumCPU()
		switch set {
		case "single":
			c.nodes = 1
		case "small":
			c.limit, procs = 1, 2 // the default of Go for a limit below two
		}
		for _, text := range settings("BENCH_SHARDS", "1,4,8") {
			shards, err := strconv.Atoi(text)
			if err != nil {
				t.Fatal(err)
			}
			c.shards = shards
			ways := []way{
				{name: "default", synced: true},
				{name: "procs+shards", synced: true, procs: procs + shards},
				{name: "slots=procs-1", synced: true, slots: procs - 1},
				{name: "aio", synced: true, aio: true},
				{name: "no sync", synced: false},
				{name: "no sync, procs+shards", synced: false, procs: procs + shards},
			}
			if set != "small" {
				ways = append(ways, way{name: "slots=procs/2", synced: true, slots: procs / 2})
				if shards > 1 {
					ways = append(ways, way{name: "procs=16", synced: true, procs: 16})
				}
			}
			only := setting("BENCH_WAYS", "")
			for _, c.way = range ways {
				if only == "" || slices.Contains(strings.Split(only, ";"), c.way.name) {
					cases = append(cases, c)
				}
			}
		}
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/shards=%d/%s", c.set, c.shards, c.way.name), func(t *testing.T) { c.run(t, window) })
	}
}

// server is one running process.
type benchServer struct {
	name                                 string
	url, raft, producer, worker, control string
	dir                                  string
	cmd                                  *exec.Cmd
	log                                  *bytes.Buffer
}

func (c processCase) run(t *testing.T, window time.Duration) {
	servers := c.start(t)
	urls := make([]string, len(servers))
	for i, s := range servers {
		urls[i] = s.url
	}
	measure := func(load string, warmup time.Duration, drive func(context.Context, *[]time.Duration)) {
		ctx, cancel := context.WithTimeout(t.Context(), warmup)
		drive(ctx, nil)
		cancel()

		before, done, machine := c.stats(t, servers), completed(t, servers), machineTimes()
		start := time.Now()
		var requests []time.Duration
		ctx, cancel = context.WithTimeout(t.Context(), window)
		drive(ctx, &requests)
		cancel()
		elapsed := time.Since(start)

		r := loadResult{
			Set: c.set, Way: c.way.name, Load: load, Nodes: c.nodes, Shards: c.shards, Limit: c.limit, Synced: c.synced,
			Rate: float64(completed(t, servers)-done) / elapsed.Seconds(), Idle: machineTimes().idleSince(machine),
		}
		if n := len(requests); n > 0 {
			slices.Sort(requests)
			r.P50, r.P99 = milliseconds(requests[n/2]), milliseconds(requests[n*99/100])
		}
		for i, after := range c.stats(t, servers) {
			r.Node = append(r.Node, summary(after.Since(before[i]), after.Procs, leads(t, servers[i]), elapsed))
		}
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("RESULT %s\n", line)
	}

	measure("http", 2*time.Second, func(ctx context.Context, requests *[]time.Duration) {
		overHTTP(ctx, urls, 32, requests)
	})

	sessions, workers := c.streams(t, servers)
	_ = grpcWarmup(sessions, 4*time.Second)
	measure("grpc", 2*time.Second, func(ctx context.Context, _ *[]time.Duration) {
		runGRPCCycle(ctx, sessions, workers, 128, 1, nil, nil)
	})
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func summary(s trial.Stats, procs, leads int, elapsed time.Duration) nodeResult {
	per := func(d time.Duration) float64 { return float64(d) / float64(elapsed) }
	p50, waiting := s.Wait(0.5)
	p99, _ := s.Wait(0.99)
	n := nodeResult{
		Procs: procs, Leads: leads, Cores: per(s.CPU), Throttled: per(s.Throttled), GC: s.GC / elapsed.Seconds(),
		Syncs: float64(s.Syncs) / elapsed.Seconds(), AtOnce: per(s.OnDisk), Full: s.Full(procs),
		WaitP50US: milliseconds(p50) * 1000, WaitP99US: milliseconds(p99) * 1000, Waiting: per(waiting),
	}
	if s.Syncs > 0 {
		n.SyncMS = milliseconds(s.OnDisk) / float64(s.Syncs)
		n.QueueMS = milliseconds(s.Queued) / float64(s.Syncs)
	}
	return n
}

// start runs the servers and returns when every shard has a leader.
func (c processCase) start(t *testing.T) []*benchServer {
	free, err := ports.Free(5 * c.nodes)
	if err != nil {
		t.Fatal(err)
	}
	disks := strings.Split(setting("BENCH_DISKS", os.TempDir()), ":")
	servers := make([]*benchServer, c.nodes)
	var peers, peerURLs []string
	for i := range servers {
		at := func(n int) string { return "127.0.0.1:" + strconv.Itoa(free[5*i+n]) }
		dir, err := os.MkdirTemp(disks[i%len(disks)], "bench-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		s := &benchServer{name: fmt.Sprintf("node-%d", i+1), url: "http://" + at(0), raft: at(1), producer: at(2), worker: at(3), control: at(4), dir: dir, log: &bytes.Buffer{}}
		servers[i] = s
		peers = append(peers, s.name+"="+s.raft)
		peerURLs = append(peerURLs, s.name+"="+s.url)
	}
	t.Cleanup(func() {
		for _, s := range servers {
			if s.cmd == nil {
				continue
			}
			_ = s.cmd.Process.Kill()
			_ = s.cmd.Wait()
			if t.Failed() {
				tail := s.log.Bytes()
				t.Logf("%s:\n%s", s.name, tail[max(0, len(tail)-4000):])
			}
		}
	})
	// The first server founds the cluster, so the others listen before it.
	for i := len(servers) - 1; i >= 0; i-- {
		s := servers[i]
		storage, _ := json.Marshal(map[string]any{"path": filepath.Join(s.dir, "data"), "numShards": c.shards, "fsyncOnCommit": c.synced})
		_, port, _ := strings.Cut(strings.TrimPrefix(s.url, "http://"), ":")
		env := []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + s.dir,
			"PORT=" + port, "CODEQ_ENV=dev", "LOG_LEVEL=error", "LOCAL_ARTIFACTS_DIR=" + filepath.Join(s.dir, "artifacts"),
			"PERSISTENCE_PROVIDER=pebble", "PERSISTENCE_CONFIG=" + string(storage),
			"PRODUCER_AUTH_PROVIDER=static", `PRODUCER_AUTH_CONFIG={"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`,
			"WORKER_AUTH_PROVIDER=static", `WORKER_AUTH_CONFIG={"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result","codeq:subscribe"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`,
			"PRODUCER_STREAM_ADDR=" + s.producer, "WORKER_STREAM_ADDR=" + s.worker,
			"STORAGE_ADMISSION_MAX_USED_FRACTION=1", "STORAGE_RESERVE_BYTES=0",
			"TRIAL_STATS_ADDR=" + s.control, "TRIAL_SYNC_SLOTS=" + strconv.Itoa(c.slots),
		}
		if c.aio {
			env = append(env, "TRIAL_SYNC_AIO=1")
		}
		if c.procs > 0 {
			env = append(env, "GOMAXPROCS="+strconv.Itoa(c.procs))
		}
		if c.nodes > 1 {
			env = append(env, "RAFT_ENABLED=true", "RAFT_MUX_ENABLED=true", "RAFT_SELF_ID="+s.name, "RAFT_BIND_ADDR="+s.raft,
				"RAFT_BOOTSTRAP="+strconv.FormatBool(i == 0), "RAFT_PEERS="+strings.Join(peers, ","), "RAFT_PEER_HTTP_ADDRS="+strings.Join(peerURLs, ","),
				"RAFT_COMMIT_MS=10")
		}
		s.cmd = exec.Command(setting("BENCH_SERVER", "codeq-server"))
		if c.limit > 0 {
			group := fmt.Sprintf("/sys/fs/cgroup/codeq-%d", i+1)
			if err := os.MkdirAll(group, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(group+"/cpu.max", []byte(fmt.Sprintf("%d 100000", c.limit*100000)), 0o644); err != nil {
				t.Fatal(err)
			}
			s.cmd = exec.Command("/bin/sh", "-c", `echo $$ > `+group+`/cgroup.procs && exec "$0"`, setting("BENCH_SERVER", "codeq-server"))
		}
		s.cmd.Env, s.cmd.Dir, s.cmd.Stdout, s.cmd.Stderr = env, s.dir, s.log, s.log
		if err := s.cmd.Start(); err != nil {
			s.cmd = nil
			t.Fatal(err)
		}
	}
	for _, s := range servers {
		wait.Until(t, 30*time.Second, s.name+" to be ready", func() bool { return get(s.url+"/readyz", nil) == nil })
		if c.nodes > 1 {
			wait.Until(t, 30*time.Second, s.name+" to know every leader", func() bool {
				status, err := raftStatus(s)
				return err == nil && len(status.Groups) == c.shards && !slices.ContainsFunc(status.Groups, func(g raftGroup) bool { return !g.HasLeader })
			})
		}
	}
	return servers
}

func get(url string, read func(io.Reader) error) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: smartTransport}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if read == nil {
		return nil
	}
	return read(resp.Body)
}

type raftGroup struct{ IsLeader, HasLeader bool }

func raftStatus(s *benchServer) (status struct{ Groups []raftGroup }, err error) {
	err = get(s.url+"/v1/codeq/raft/status", func(r io.Reader) error { return json.NewDecoder(r).Decode(&status) })
	return status, err
}

func leads(t *testing.T, s *benchServer) int {
	t.Helper()
	status, err := raftStatus(s)
	if err != nil {
		return 0
	}
	n := 0
	for _, g := range status.Groups {
		if g.IsLeader {
			n++
		}
	}
	return n
}

func (c processCase) stats(t *testing.T, servers []*benchServer) []trial.Stats {
	t.Helper()
	all := make([]trial.Stats, len(servers))
	for i, s := range servers {
		if err := get("http://"+s.control+"/stats", func(r io.Reader) error { return gob.NewDecoder(r).Decode(&all[i]) }); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

// completed counts the results that the servers have accepted.
func completed(t *testing.T, servers []*benchServer) int64 {
	t.Helper()
	total := 0.0
	for _, s := range servers {
		err := get(s.url+"/metrics", func(r io.Reader) error {
			text, err := io.ReadAll(r)
			for line := range strings.Lines(string(text)) {
				if strings.HasPrefix(line, "codeq_task_completed_total") {
					value, _ := strconv.ParseFloat(strings.TrimSpace(line[strings.LastIndex(line, " ")+1:]), 64)
					total += value
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return int64(total)
}

func (c processCase) streams(t *testing.T, servers []*benchServer) ([]*producerclient.Session, []*workerclient.Client) {
	t.Helper()
	var sessions []*producerclient.Session
	var workers []*workerclient.Client
	for _, s := range servers {
		for range 12 / len(servers) {
			client, err := producerclient.New(producerclient.Config{Addr: s.producer, Token: "dev-token"})
			if err != nil {
				t.Fatal(err)
			}
			session, err := client.Connect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { session.Close() })
			sessions = append(sessions, session)
		}
		worker, err := workerclient.New(workerclient.Config{Addr: s.worker, Token: "dev-token", Commands: []string{"GENERATE_MASTER"}, Concurrency: 384 / len(servers), LeaseSeconds: 60})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = worker.Close() })
		workers = append(workers, worker)
	}
	return sessions, workers
}

// overHTTP has every client create, claim and complete one task after the
// other. It asks the servers in turn and follows a redirect to the leader.
func overHTTP(ctx context.Context, urls []string, clients int, requests *[]time.Duration) {
	var turn atomic.Int64
	var mu sync.Mutex
	var all sync.WaitGroup
	for range clients {
		all.Go(func() {
			client := newSmartClient(3 * time.Second)
			var took []time.Duration
			post := func(path, body string) string {
				start := time.Now()
				answer := smartPostRaw(client, urls[int(turn.Add(1))%len(urls)]+path, body)
				took = append(took, time.Since(start))
				return answer
			}
			for ctx.Err() == nil {
				if post("/v1/codeq/tasks", `{"command":"GENERATE_MASTER","payload":{"bench":true},"priority":5}`) == "" {
					continue
				}
				var task struct{ ID string }
				claimed := post("/v1/codeq/tasks/claim", `{"commands":["GENERATE_MASTER"],"leaseSeconds":60,"waitSeconds":0}`)
				if json.Unmarshal([]byte(claimed), &task) == nil && task.ID != "" {
					post("/v1/codeq/tasks/"+task.ID+"/result", `{"status":"COMPLETED","result":{"ok":true}}`)
				}
			}
			if requests != nil {
				mu.Lock()
				defer mu.Unlock()
				*requests = append(*requests, took...)
			}
		})
	}
	all.Wait()
}

// cpuTimes are the times of all processors of the machine since it started.
type cpuTimes struct{ idle, all float64 }

func machineTimes() cpuTimes {
	text, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}
	}
	line, _, _ := strings.Cut(string(text), "\n")
	var c cpuTimes
	for i, field := range strings.Fields(line)[1:9] {
		value, _ := strconv.ParseFloat(field, 64)
		c.all += value
		if i == 3 || i == 4 { // idle, and idle while something waits for a disk
			c.idle += value
		}
	}
	return c
}

func (c cpuTimes) idleSince(before cpuTimes) float64 {
	if c.all == before.all {
		return -1
	}
	return (c.idle - before.idle) / (c.all - before.all)
}
