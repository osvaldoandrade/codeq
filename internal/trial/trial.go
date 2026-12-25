// Package trial holds what the measurements of issue 880 need in a server. It
// lives on a temporary branch only.
//
//	TRIAL_SYNC_SLOTS=n    at most n syncs of this process are on the disk at once
//	TRIAL_SYNC_AIO=1      a sync goes through the asynchronous I/O of Linux and
//	                      holds no Go processor
//	TRIAL_STATS_ADDR=a    GET /stats answers with a Stats, POST /stop stops the server
package trial

import (
	"encoding/gob"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/vfs"
)

// Stats is what a server has counted since its start.
type Stats struct {
	Procs int // GOMAXPROCS
	// Syncs are the syncs of the files of the stores that have ended, OnDisk how
	// long they took and Queued how long they waited for a slot before.
	Syncs          int64
	OnDisk, Queued time.Duration
	// AtOnce says how long so many syncs were on the disk at the same time.
	AtOnce [maxAtOnce]time.Duration
	// CPU is the time of all threads, Throttled how long the limit of the control
	// group stopped them.
	CPU, Throttled time.Duration
	GC             float64 // seconds of CPU, without the marking of idle processors
	// Waits is how long goroutines that could run waited for a Go processor, as
	// the runtime counts it: Waits[i] of them between Bounds[i] and Bounds[i+1].
	Waits  []uint64
	Bounds []float64
}

const maxAtOnce = 65

var state struct {
	sync.Mutex
	stats Stats
	now   int
	since time.Time
}

func change(by int) {
	at := time.Now()
	state.stats.AtOnce[min(state.now, maxAtOnce-1)] += at.Sub(state.since)
	state.now, state.since = state.now+by, at
}

var (
	slots chan struct{}
	aio   func(fd uintptr, dataOnly bool) error
)

// Start reads the environment. The server calls it before it opens a store.
func Start() {
	state.since = time.Now()
	if n, _ := strconv.Atoi(os.Getenv("TRIAL_SYNC_SLOTS")); n > 0 {
		slots = make(chan struct{}, n)
	}
	if os.Getenv("TRIAL_SYNC_AIO") == "1" {
		var err error
		if aio, err = startAIO(); err != nil {
			panic(err)
		}
	}
	addr := os.Getenv("TRIAL_STATS_ADDR")
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) { _ = gob.NewEncoder(w).Encode(read()) })
	mux.HandleFunc("POST /stop", func(http.ResponseWriter, *http.Request) { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
	go func() { panic((&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: time.Second}).ListenAndServe()) }()
}

func read() Stats {
	state.Lock()
	change(0)
	s := state.stats
	state.Unlock()

	s.Procs = runtime.GOMAXPROCS(0)
	var used syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &used) == nil {
		s.CPU = time.Duration(used.Utime.Nano() + used.Stime.Nano())
	}
	s.Throttled = throttled()
	samples := []metrics.Sample{
		{Name: "/sched/latencies:seconds"},
		{Name: "/cpu/classes/gc/mark/assist:cpu-seconds"},
		{Name: "/cpu/classes/gc/mark/dedicated:cpu-seconds"},
		{Name: "/cpu/classes/gc/pause:cpu-seconds"},
	}
	metrics.Read(samples)
	h := samples[0].Value.Float64Histogram()
	s.Waits, s.Bounds = h.Counts, h.Buckets
	for _, sample := range samples[1:] {
		s.GC += sample.Value.Float64()
	}
	return s
}

// throttled reads how long the limit of the control group stopped the process.
func throttled() time.Duration {
	group, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	_, path, _ := strings.Cut(strings.TrimSpace(string(group)), "::")
	stat, err := os.ReadFile("/sys/fs/cgroup" + path + "/cpu.stat")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(stat)) {
		if text, found := strings.CutPrefix(line, "throttled_usec "); found {
			us, _ := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			return time.Duration(us) * time.Microsecond
		}
	}
	return 0
}

// Since returns what was counted between two readings.
func (s Stats) Since(before Stats) Stats {
	s.Syncs -= before.Syncs
	s.OnDisk -= before.OnDisk
	s.Queued -= before.Queued
	s.CPU -= before.CPU
	s.Throttled -= before.Throttled
	s.GC -= before.GC
	for i := range s.AtOnce {
		s.AtOnce[i] -= before.AtOnce[i]
	}
	s.Waits = append([]uint64(nil), s.Waits...)
	for i := range before.Waits {
		s.Waits[i] -= before.Waits[i]
	}
	return s
}

// Full is the share of the time in which at least so many syncs were on the disk.
func (s Stats) Full(n int) float64 {
	var all, full time.Duration
	for i, d := range s.AtOnce {
		all += d
		if i >= n {
			full += d
		}
	}
	return float64(full) / float64(all)
}

// Wait returns the wait for a Go processor that the share q of all waits stays
// under, and the sum of all waits, both from the bounds of the histogram.
func (s Stats) Wait(q float64) (quantile, sum time.Duration) {
	total := uint64(0)
	for _, n := range s.Waits {
		total += n
	}
	seen := uint64(0)
	found := false
	for i, n := range s.Waits {
		lower, upper := s.Bounds[i], s.Bounds[i+1]
		if math.IsInf(lower, -1) {
			lower = 0
		}
		if math.IsInf(upper, 1) {
			upper = lower
		}
		sum += time.Duration(float64(n) * (lower + upper) / 2 * float64(time.Second))
		if seen += n; !found && total > 0 && float64(seen) >= q*float64(total) {
			quantile, found = time.Duration(upper*float64(time.Second)), true
		}
	}
	return quantile, sum
}

// FS is the file system of the stores.
func FS() vfs.FS { return fs{vfs.Default} }

type fs struct{ vfs.FS }

func (f fs) Create(name string) (vfs.File, error) { return wrap(f.FS.Create(name)) }

func (f fs) OpenReadWrite(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	return wrap(f.FS.OpenReadWrite(name, opts...))
}

func (f fs) ReuseForWrite(oldName, newName string) (vfs.File, error) {
	return wrap(f.FS.ReuseForWrite(oldName, newName))
}

func wrap(f vfs.File, err error) (vfs.File, error) {
	if err != nil {
		return nil, err
	}
	return file{f}, nil
}

type file struct{ vfs.File }

func (f file) Sync() error     { return f.sync(false, f.File.Sync) }
func (f file) SyncData() error { return f.sync(true, f.File.SyncData) }

func (f file) sync(dataOnly bool, call func() error) error {
	asked := time.Now()
	if slots != nil {
		slots <- struct{}{}
		defer func() { <-slots }()
	}
	began := time.Now()
	state.Lock()
	change(1)
	state.Unlock()

	var err error
	if aio != nil {
		err = aio(f.Fd(), dataOnly)
	} else {
		err = call()
	}

	state.Lock()
	change(-1)
	state.stats.Syncs++
	state.stats.Queued += began.Sub(asked)
	state.stats.OnDisk += time.Since(began)
	state.Unlock()
	return err
}
