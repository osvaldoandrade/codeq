package processors

import (
	"encoding/json"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/cgroup"
)

func TestChoose(t *testing.T) {
	for name, c := range map[string]struct {
		node  node
		value int
		why   string
	}{
		"more shards than processors":  {node{shards: 8, syncs: true, own: 4, cpus: 4}, 9, raised},
		"as many shards as processors": {node{shards: 4, syncs: true, own: 4, cpus: 4}, 5, raised},
		"one processor":                {node{shards: 2, syncs: true, own: 1, cpus: 1}, 3, raised},
		// Go looks at the processors again while it runs, and NumCPU does not.
		"processors were added": {node{shards: 12, syncs: true, own: 8, cpus: 4}, 13, raised},

		"a processor more than shards": {node{shards: 3, syncs: true, own: 4, cpus: 4}, 4, leftToGo},
		"one shard":                    {node{shards: 1, syncs: true, own: 1, cpus: 1}, 1, leftToGo},
		"no syncs":                     {node{shards: 8, own: 4, cpus: 4}, 4, leftToGo},
		"no syncs under a limit":       {node{shards: 8, own: 2, cpus: 4, limit: 2}, 2, leftToGo},
		"few shards under a limit":     {node{shards: 2, syncs: true, own: 3, cpus: 4, limit: 3}, 3, leftToGo},

		"as many shards as the limit": {node{shards: 2, syncs: true, own: 2, cpus: 4, limit: 2}, 2, leftToLimit},
		"more shards than the limit":  {node{shards: 8, syncs: true, own: 2, cpus: 4, limit: 2}, 2, leftToLimit},
		// Go makes at least 2 of a limit and rounds it up.
		"half of a small machine":        {node{shards: 4, syncs: true, own: 2, cpus: 2, limit: 1}, 2, leftToLimit},
		"a limit that is rounded up":     {node{shards: 8, syncs: true, own: 4, cpus: 4, limit: 3.5}, 4, leftToLimit},
		"a limit that only Go has found": {node{shards: 8, syncs: true, own: 2, cpus: 4}, 2, leftToLimit},
		"a limit of the whole machine":   {node{shards: 8, syncs: true, own: 4, cpus: 4, limit: 4}, 9, raised},
		"a limit of more than a machine": {node{shards: 8, syncs: true, own: 4, cpus: 4, limit: 6}, 9, raised},

		"set by the operator":               {node{shards: 8, syncs: true, operator: true, own: 4, cpus: 4}, 4, setByOperator},
		"set by the operator above it":      {node{shards: 8, syncs: true, operator: true, own: 16, cpus: 4}, 16, setByOperator},
		"set by the operator under a limit": {node{shards: 8, syncs: true, operator: true, own: 1, cpus: 4}, 1, setByOperator},
		"set by the operator, no syncs":     {node{shards: 1, operator: true, own: 2, cpus: 4}, 2, setByOperator},
	} {
		if value, why := c.node.choose(); value != c.value || why != c.why {
			t.Errorf("%s: %d, %q; want %d, %q", name, value, why, c.value, c.why)
		}
	}
}

// The files of a container say how much of each period the process may run on a
// processor.
func TestLimitOf(t *testing.T) {
	const v1 = "cpu/cpu.cfs_"
	for name, c := range map[string]struct {
		files map[string]string
		want  float64
	}{
		"two processors":      {map[string]string{"cpu.max": "200000 100000\n"}, 2},
		"half a processor":    {map[string]string{"cpu.max": "50000 100000\n"}, 0.5},
		"another period":      {map[string]string{"cpu.max": "15000 10000\n"}, 1.5},
		"no limit":            {map[string]string{"cpu.max": "max 100000\n"}, 0},
		"cgroup v1":           {map[string]string{v1 + "quota_us": "150000\n", v1 + "period_us": "100000\n"}, 1.5},
		"cgroup v1, none":     {map[string]string{v1 + "quota_us": "-1\n", v1 + "period_us": "100000\n"}, 0},
		"no files":            {nil, 0},
		"half of the files":   {map[string]string{v1 + "quota_us": "150000\n"}, 0},
		"something else":      {map[string]string{"cpu.max": "a lot\n"}, 0},
		"a period of nothing": {map[string]string{"cpu.max": "100000 0\n"}, 0},
	} {
		root := t.TempDir()
		for file, content := range c.files {
			path := filepath.Join(root, file)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := limitOf(cgroup.Source{Root: root, SelfCgroup: filepath.Join(root, "absent")}); got != c.want {
			t.Errorf("%s: a limit of %v processors, want %v", name, got, c.want)
		}
	}
}

// Go uses a GOMAXPROCS that is a positive number and nothing else.
func TestInEnvironment(t *testing.T) {
	counts := []string{"6", "+6"}
	for _, value := range append(counts, "", "0", "-2", "auto", "2.5", " 4", "4294967296") {
		t.Setenv(variable, value)
		if got, want := inEnvironment(), slices.Contains(counts, value); got != want {
			t.Errorf("GOMAXPROCS=%q counts as set: %t, want %t", value, got, want)
		}
	}
}

// container is a Go runtime on some processors with a CPU limit that changes.
// Like the real one it follows the limit until somebody sets GOMAXPROCS.
type container struct {
	mu        sync.Mutex
	cpus, set int
	limit     float64 // 0 for none
}

func (c *container) gomaxprocs(n int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	before := c.set
	if before == 0 {
		before = c.cpus
		if c.limit > 0 {
			before = min(c.cpus, max(2, int(math.Ceil(c.limit))))
		}
	}
	if n > 0 {
		c.set = n
	}
	return before
}

func (c *container) setDefault() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set = 0
}

func (c *container) setLimit(cpus float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = cpus
}

func (c *container) process() process {
	limit := func() float64 {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.limit
	}
	return process{c.gomaxprocs, c.setDefault, func() int { return c.cpus }, limit}
}

// line is a line of the log.
type line struct {
	Msg        string
	Event      string
	GOMAXPROCS int
	CPUs       int
	Shards     int
	Try        string
}

// logged keeps the lines that a logger writes to it.
type logged struct {
	mu    sync.Mutex
	lines []line
}

func (l *logged) Write(p []byte) (int, error) {
	var next line
	if err := json.Unmarshal(p, &next); err != nil {
		return 0, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, next)
	return len(p), nil
}

// take returns the lines since the last call.
func (l *logged) take() []line {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.lines
	l.lines = nil
	return taken
}

func (l *logged) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(l, nil)) }

// The limit of a container can appear, change and go away while the server
// runs. The node follows within an interval, says so once, and leaves the value
// to Go in the end.
func TestKeepFollowsTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const none = 0
		c := &container{cpus: 4}
		log := &logged{}
		stop := keep(&keeper{node: node{shards: 8, syncs: true}, process: c.process(), logger: log.logger()})
		expect := func(step string, value int, want ...line) {
			t.Helper()
			if got := c.gomaxprocs(0); got != value {
				t.Errorf("%s: GOMAXPROCS is %d, want %d", step, got, value)
			}
			if got := log.take(); !slices.Equal(got, want) {
				t.Errorf("%s: the log says %+v, want %+v", step, got, want)
			}
		}
		wait := func() {
			time.Sleep(interval)
			synctest.Wait()
		}
		above := line{raised, event, 9, 4, 8, ""}

		expect("at the start", 9, above)
		wait()
		expect("nothing has changed", 9)

		c.setLimit(2)
		expect("before the next look", 9)
		wait()
		expect("a limit has appeared", 2, line{leftToLimit, event, 2, 4, 8, "GOMAXPROCS=9"})
		c.setLimit(3)
		expect("Go follows the limit without us", 3)
		wait()
		expect("the limit has changed", 3, line{leftToLimit, event, 3, 4, 8, "GOMAXPROCS=9"})

		c.setLimit(none)
		wait()
		expect("the limit is gone", 9, above)

		c.setLimit(3.5)
		wait()
		expect("the limit is less than the processors, and Go rounds it up to them", 4, line{leftToLimit, event, 4, 4, 8, "GOMAXPROCS=9"})
		c.setLimit(4)
		wait()
		expect("the limit is as much as there is", 9, above)

		stop()
		expect("the server has stopped", 4)
		wait()
		expect("nobody looks any more", 4)
	})
}

// A node on which the choice cannot change keeps the runtime as it is, and the
// log still says which value is in force.
func TestKeepLeavesOthersAlone(t *testing.T) {
	for name, c := range map[string]struct {
		node node
		why  string
	}{
		"one shard":           {node{shards: 1, syncs: true}, leftToGo},
		"no syncs":            {node{shards: 8}, leftToGo},
		"set by the operator": {node{shards: 8, syncs: true, operator: true}, setByOperator},
	} {
		t.Run(name, func(t *testing.T) {
			log := &logged{}
			never := func() { t.Error("GOMAXPROCS was given to Go, which had it or must not have it") }
			read := func(n int) int {
				if n != 0 {
					t.Errorf("GOMAXPROCS was set to %d", n)
				}
				return 1
			}
			one, none := func() int { return 1 }, func() float64 { return 0 }
			keep(&keeper{node: c.node, process: process{read, never, one, none}, logger: log.logger()})()
			if got, want := log.take(), []line{{c.why, event, 1, 1, c.node.shards, ""}}; !slices.Equal(got, want) {
				t.Errorf("the log says %+v, want %+v", got, want)
			}
		})
	}
}

// The real runtime does what the container of these tests does.
func TestKeepWithGo(t *testing.T) {
	t.Setenv(variable, "")
	own := runtime.GOMAXPROCS(0)
	if own != runtime.NumCPU() {
		t.Skip("needs a process without a CPU limit and without GOMAXPROCS")
	}
	log := &logged{}
	stop := Keep(log.logger(), own+1, true)
	if got := runtime.GOMAXPROCS(0); got != own+2 {
		t.Errorf("GOMAXPROCS is %d with %d shards on %d processors, want %d", got, own+1, own, own+2)
	}
	if got, want := log.take(), []line{{raised, event, own + 2, own, own + 1, ""}}; !slices.Equal(got, want) {
		t.Errorf("the log says %+v, want %+v", got, want)
	}
	stop()
	if got := runtime.GOMAXPROCS(0); got != own {
		t.Errorf("GOMAXPROCS is %d after the stop, want %d again", got, own)
	}
}
