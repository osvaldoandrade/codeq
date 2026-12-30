//go:build bench && unix

package server

// Not part of the repository. The workflow of the branch trial/perf-full copies
// this file into internal/bootstrap/server of each build that it measures.
//
// It measures servers that run in processes of their own, each with a disk of its
// own, as the sections "A node that was away" and "Several shards" of
// docs/performance.md describe them. It reads only what a server shows to
// everybody: /readyz, /metrics and /v1/codeq/raft/status.

import (
	"bytes"
	"cmp"
	"context"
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
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

func perfSetting(name, fallback string) string { return cmp.Or(os.Getenv(name), fallback) }

func perfNumber(t *testing.T, text string) int {
	t.Helper()
	n, err := strconv.Atoi(text)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPerfProcesses runs the cases of PERF_PLAN, which are
//
//	away/<http or grpc>/<shards>         a node of three is killed and comes back
//	load/<nodes>/<processors>/<shards>   tasks per second over HTTP and over gRPC;
//	                                     0 processors leaves a node all of the machine
//
// PERF_SERVER is the server, and PERF_DISKS has a directory for each node.
func TestPerfProcesses(t *testing.T) {
	window, err := time.ParseDuration(perfSetting("PERF_WINDOW", "8s"))
	if err != nil {
		t.Fatal(err)
	}
	away, err := time.ParseDuration(perfSetting("PERF_AWAY", "30s"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range strings.Fields(os.Getenv("PERF_PLAN")) {
		f := strings.Split(entry, "/")
		t.Run(entry, func(t *testing.T) {
			switch {
			case f[0] == "away" && len(f) == 3:
				perfAway(t, f[1], perfNumber(t, f[2]), away)
			case f[0] == "load" && len(f) == 4:
				perfLoad(t, perfNumber(t, f[1]), perfNumber(t, f[2]), perfNumber(t, f[3]), window)
			default:
				t.Fatalf("unknown case %q", entry)
			}
		})
	}
}

// perfServer is one process.
type perfServer struct {
	name                        string
	url, raft, producer, worker string
	dir                         string
	args, env                   []string
	cmd                         *exec.Cmd
	log                         *bytes.Buffer
}

// perfStart runs the servers and returns when every shard has a leader. With
// pinned over 0 each server sees so many processors of the machine: the first
// node the first ones, the next node those after them, and then again from the
// first.
func perfStart(t *testing.T, nodes, pinned, shards int) []*perfServer {
	t.Helper()
	free, err := ports.Free(4 * nodes)
	if err != nil {
		t.Fatal(err)
	}
	disks := strings.Split(perfSetting("PERF_DISKS", os.TempDir()), ":")
	servers := make([]*perfServer, nodes)
	var peers, peerURLs []string
	for i := range servers {
		at := func(n int) string { return "127.0.0.1:" + strconv.Itoa(free[4*i+n]) }
		dir, err := os.MkdirTemp(disks[i%len(disks)], "perf-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		s := &perfServer{name: fmt.Sprintf("node-%d", i+1), url: "http://" + at(0), raft: at(1), producer: at(2), worker: at(3), dir: dir, log: &bytes.Buffer{}}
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
		storage, _ := json.Marshal(map[string]any{"path": filepath.Join(s.dir, "data"), "numShards": shards, "fsyncOnCommit": true})
		_, port, _ := strings.Cut(strings.TrimPrefix(s.url, "http://"), ":")
		s.env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + s.dir,
			"PORT=" + port, "CODEQ_ENV=dev", "LOG_LEVEL=error",
			"PERSISTENCE_PROVIDER=pebble", "PERSISTENCE_CONFIG=" + string(storage),
			"PRODUCER_AUTH_PROVIDER=static", `PRODUCER_AUTH_CONFIG={"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`,
			"WORKER_AUTH_PROVIDER=static", `WORKER_AUTH_CONFIG={"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`,
			"PRODUCER_STREAM_ADDR=" + s.producer, "WORKER_STREAM_ADDR=" + s.worker,
			"STORAGE_ADMISSION_MAX_USED_FRACTION=1", "STORAGE_RESERVE_BYTES=0",
		}
		if nodes > 1 {
			s.env = append(s.env, "RAFT_ENABLED=true", "RAFT_MUX_ENABLED=true", "RAFT_SELF_ID="+s.name, "RAFT_BIND_ADDR="+s.raft,
				"RAFT_BOOTSTRAP="+strconv.FormatBool(i == 0), "RAFT_PEERS="+strings.Join(peers, ","), "RAFT_PEER_HTTP_ADDRS="+strings.Join(peerURLs, ","),
				"RAFT_COMMIT_MS=10")
		}
		s.args = []string{perfSetting("PERF_SERVER", "codeq-server")}
		if pinned > 0 {
			first := i * pinned % (runtime.NumCPU() / pinned * pinned)
			s.args = append([]string{"taskset", "-c", fmt.Sprintf("%d-%d", first, first+pinned-1)}, s.args...)
		}
		s.launch(t)
	}
	for _, s := range servers {
		wait.Until(t, 60*time.Second, s.name+" to be ready", func() bool { return perfGet(s.url+"/readyz", nil) == nil })
		if nodes > 1 {
			wait.Until(t, 60*time.Second, s.name+" to know every leader", func() bool {
				var status struct{ Groups []struct{ HasLeader bool } }
				err := perfGet(s.url+"/v1/codeq/raft/status", func(r io.Reader) error { return json.NewDecoder(r).Decode(&status) })
				return err == nil && len(status.Groups) == shards && !slices.ContainsFunc(status.Groups, func(g struct{ HasLeader bool }) bool { return !g.HasLeader })
			})
		}
	}
	return servers
}

// launch starts the process, for the first time or again.
func (s *perfServer) launch(t *testing.T) {
	t.Helper()
	s.cmd = exec.Command(s.args[0], s.args[1:]...)
	s.cmd.Env, s.cmd.Dir, s.cmd.Stdout, s.cmd.Stderr = s.env, s.dir, s.log, s.log
	if err := s.cmd.Start(); err != nil {
		s.cmd = nil
		t.Fatal(err)
	}
}

var perfClient = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 4}}

func perfGet(url string, read func(io.Reader) error) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := perfClient.Do(req)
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

// perfState is what the metrics of a server say at one moment.
type perfState struct {
	completed       float64 // results that it has accepted
	commit, applied map[string]float64
	threads         float64 // GOMAXPROCS, or 0 when the server does not say
	cpu             float64 // seconds of processor time of the process
	syncs           float64 // syncs of its stores
	disk, debt      float64 // bytes of its stores on the disk, and bytes that wait for a compaction
	written, read   float64 // bytes that the process had written to the disk and read from it
}

func perfRead(s *perfServer) (perfState, error) {
	state := perfState{commit: map[string]float64{}, applied: map[string]float64{}}
	err := perfGet(s.url+"/metrics", func(r io.Reader) error {
		text, err := io.ReadAll(r)
		for line := range strings.Lines(string(text)) {
			if strings.HasPrefix(line, "#") {
				continue
			}
			series, number, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				continue
			}
			value, _ := strconv.ParseFloat(strings.TrimSpace(number), 64)
			name, labels, _ := strings.Cut(series, "{")
			switch name {
			case "codeq_task_completed_total":
				state.completed += value
			case "codeq_raft_commit_index":
				state.commit[labels] = value
			case "codeq_raft_applied_index":
				state.applied[labels] = value
			case "go_sched_gomaxprocs_threads":
				state.threads = value
			case "process_cpu_seconds_total":
				state.cpu = value
			case "codeq_storage_sync_total":
				state.syncs += value
			case "codeq_pebble_disk_usage_bytes":
				state.disk += value
			case "codeq_pebble_compaction_debt_bytes":
				state.debt += value
			}
		}
		return err
	})
	if s.cmd != nil && s.cmd.Process != nil {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/io", s.cmd.Process.Pid))
		for line := range strings.Lines(string(raw)) {
			if v, ok := strings.CutPrefix(line, "write_bytes: "); ok {
				state.written, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
			}
			if v, ok := strings.CutPrefix(line, "read_bytes: "); ok {
				state.read, _ = strconv.ParseFloat(strings.TrimSpace(v), 64)
			}
		}
	}
	return state, err
}

func perfReadAll(t *testing.T, servers []*perfServer) []perfState {
	t.Helper()
	all := make([]perfState, len(servers))
	for i, s := range servers {
		var err error
		if all[i], err = perfRead(s); err != nil {
			t.Fatal(err)
		}
	}
	return all
}

func perfCompleted(states []perfState) (n float64) {
	for _, s := range states {
		n += s.completed
	}
	return n
}

func perfCPU(states []perfState) (n float64) {
	for _, s := range states {
		n += s.cpu
	}
	return n
}

// perfSum adds up one value of every server.
func perfSum(states []perfState, of func(perfState) float64) (n float64) {
	for _, s := range states {
		n += of(s)
	}
	return n
}

// perfStreams opens producers and a worker on every server.
func perfStreams(t *testing.T, servers []*perfServer, producers, slots int) ([]*producerclient.Client, []*workerclient.Client) {
	t.Helper()
	var clients []*producerclient.Client
	var workers []*workerclient.Client
	for _, s := range servers {
		for range producers {
			client, err := producerclient.New(producerclient.Config{Addr: s.producer, Token: "dev-token", Insecure: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			clients = append(clients, client)
		}
		worker, err := workerclient.New(workerclient.Config{
			Addr: s.worker, Token: "dev-token", Insecure: true, Commands: []string{"GENERATE_MASTER"}, Concurrency: slots, LeaseSeconds: 60,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = worker.Close() })
		workers = append(workers, worker)
	}
	return clients, workers
}

// perfOverHTTP has every client create, claim and complete one task after the
// other, as runSmartCycle does. It asks the servers in turn and follows a
// redirect to the leader.
func perfOverHTTP(ctx context.Context, servers []*perfServer, clients int) {
	var turn atomic.Int64
	var running sync.WaitGroup
	for range clients {
		running.Go(func() {
			client := newSmartClient(3 * time.Second)
			post := func(path, body string) string {
				return smartPostRaw(client, servers[int(turn.Add(1))%len(servers)].url+path, body)
			}
			for ctx.Err() == nil {
				if post("/v1/codeq/tasks", `{"command":"GENERATE_MASTER","payload":{"bench":true},"priority":5}`) == "" {
					time.Sleep(10 * time.Millisecond) // no leader, for example
					continue
				}
				var task struct{ ID string }
				claimed := post("/v1/codeq/tasks/claim", `{"commands":["GENERATE_MASTER"],"leaseSeconds":60,"waitSeconds":0}`)
				if json.Unmarshal([]byte(claimed), &task) == nil && task.ID != "" {
					post("/v1/codeq/tasks/"+task.ID+"/result", `{"status":"COMPLETED","result":{"ok":true}}`)
				}
			}
		})
	}
	running.Wait()
}

// perfLoad measures a new set of servers under the load of
// TestRaftBench_SmartRouting, and then under the one of TestRaftBench_GRPC.
func perfLoad(t *testing.T, nodes, pinned, shards int, window time.Duration) {
	servers := perfStart(t, nodes, pinned, shards)
	measure := func(load string, drive func(context.Context)) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		drive(ctx)
		cancel()
		before := perfReadAll(t, servers)
		start := time.Now()
		ctx, cancel = context.WithTimeout(t.Context(), window)
		drive(ctx)
		cancel()
		elapsed := time.Since(start).Seconds()
		after := perfReadAll(t, servers)
		tasks := perfCompleted(after) - perfCompleted(before)
		// since returns how much a value of all servers grew in the window, for a task.
		since := func(of func(perfState) float64) float64 {
			if tasks <= 0 {
				return 0
			}
			return (perfSum(after, of) - perfSum(before, of)) / tasks
		}
		fmt.Printf("RESULT kind=load load=%s nodes=%d procs=%d shards=%d rate=%.0f server_cpu_us=%.1f threads=%.0f"+
			" written_per_task=%.0f read_per_task=%.0f syncs_per_task=%.3f disk_bytes=%.0f debt_bytes=%.0f\n",
			load, nodes, pinned, shards, tasks/elapsed, since(func(s perfState) float64 { return s.cpu })*1e6, after[0].threads,
			since(func(s perfState) float64 { return s.written }), since(func(s perfState) float64 { return s.read }),
			since(func(s perfState) float64 { return s.syncs }),
			perfSum(after, func(s perfState) float64 { return s.disk }), perfSum(after, func(s perfState) float64 { return s.debt }))
	}
	measure("http", func(ctx context.Context) { perfOverHTTP(ctx, servers, 32) })
	producers, workers := perfStreams(t, servers, 12/len(servers), 384/len(servers))
	_ = grpcWarmup(producers, 4*time.Second)
	measure("grpc", func(ctx context.Context) { runGRPCCycle(ctx, producers, workers, 128, 1, nil, nil) })
}

// perfNear is how many entries of each shard a node may lack to count as caught
// up. A node under load always lacks the ones that are under way.
const perfNear = 8

// perfAway kills a node of a new cluster under the load of 64 clients, starts it
// again after a while and waits until it is where the others are.
func perfAway(t *testing.T, load string, shards int, away time.Duration) {
	const clients = 64
	servers := perfStart(t, 3, 0, shards)
	others, node := servers[:2], servers[2]
	drive := func(ctx context.Context) { perfOverHTTP(ctx, others, clients) }
	if load == "grpc" {
		producers, workers := perfStreams(t, others, 6, clients)
		_ = grpcWarmup(producers, 4*time.Second)
		drive = func(ctx context.Context) { runGRPCCycle(ctx, producers, workers, clients, 1, nil, nil) }
	}
	ctx, stop := context.WithCancel(t.Context())
	var driving sync.WaitGroup
	defer driving.Wait()
	defer stop()
	driving.Go(func() { drive(ctx) })

	// rate returns the tasks per second since the last call.
	since, last := time.Now(), 0.0
	rate := func() float64 {
		now, done := time.Now(), perfCompleted(perfReadAll(t, others))
		r := (done - last) / now.Sub(since).Seconds()
		since, last = now, done
		return r
	}
	// newest returns the last entry of each shard that one of the others knows
	// to be committed.
	newest := func() map[string]float64 {
		all := perfReadAll(t, others)
		for shard, index := range all[1].commit {
			all[0].commit[shard] = max(all[0].commit[shard], index)
		}
		return all[0].commit
	}
	time.Sleep(2 * time.Second)
	rate()
	time.Sleep(5 * time.Second)
	with := rate()

	_ = node.cmd.Process.Kill()
	_ = node.cmd.Wait()
	then, killed := newest(), time.Now()
	time.Sleep(away)
	without, gone := rate(), time.Since(killed).Seconds()
	missed := 0.0
	for shard, index := range newest() {
		missed += index - then[shard]
	}

	// The others are asked first, so the node never lacks less than it seems to.
	behind := func() (lacks, has float64, known bool) {
		there := newest()
		here, err := perfRead(node)
		if err != nil || len(here.applied) != shards {
			return 0, 0, false
		}
		for shard, index := range there {
			has += here.applied[shard]
			lacks += max(0, index-here.applied[shard])
		}
		return lacks, has, true
	}
	start := time.Now()
	node.launch(t)
	ready, first, caughtUp, had, lacks := -1.0, -1.0, -1.0, 0.0, 0.0
	for time.Since(start) < 120*time.Second {
		if ready < 0 && perfGet(node.url+"/readyz", nil) == nil {
			ready = time.Since(start).Seconds()
		}
		var has float64
		var known bool
		if lacks, has, known = behind(); known && has > 0 {
			if had == 0 {
				had = has
			}
			if has > had && first < 0 {
				first = time.Since(start).Seconds()
			}
			if lacks <= float64(perfNear*shards) && first >= 0 {
				caughtUp = time.Since(start).Seconds()
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	for began := time.Now(); ready < 0 && time.Since(began) < 30*time.Second; time.Sleep(20 * time.Millisecond) {
		if perfGet(node.url+"/readyz", nil) == nil {
			ready = time.Since(start).Seconds()
		}
	}
	catchingUp := rate()
	time.Sleep(3 * time.Second)
	after := -1.0
	if caughtUp >= 0 {
		after = caughtUp - first
	}
	fmt.Printf("RESULT kind=away load=%s shards=%d away_s=%.1f missed=%.0f first_s=%.2f caught_up_s=%.2f after_first_s=%.2f ready_s=%.2f still_behind=%.0f rate_with=%.0f rate_without=%.0f rate_catching_up=%.0f rate_then=%.0f\n",
		load, shards, gone, missed, first, caughtUp, after, ready, lacks, with, without, catchingUp, rate())
}
