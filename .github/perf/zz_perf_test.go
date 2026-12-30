//go:build bench && unix

package bench

// Not part of the repository. The workflow of the branch trial/perf-full copies
// this file into internal/bench of each build that it measures.

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// perfCount is what the process has used up to one moment.
type perfCount struct {
	cpu            time.Duration
	mallocs, bytes uint64
	written, read  int64 // bytes to and from the disk, as /proc/self/io has them
}

// perfDisk returns how much the process has had written to the disk and read
// from it, or nothing where the system does not say.
func perfDisk() (written, read int64) {
	raw, _ := os.ReadFile("/proc/self/io")
	for line := range strings.Lines(string(raw)) {
		if v, ok := strings.CutPrefix(line, "write_bytes: "); ok {
			written, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
		if v, ok := strings.CutPrefix(line, "read_bytes: "); ok {
			read, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	return written, read
}

func perfTake(t *testing.T) perfCount {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	written, read := perfDisk()
	return perfCount{cpu: time.Duration(usage.Utime.Nano() + usage.Stime.Nano()), mallocs: mem.Mallocs, bytes: mem.TotalAlloc, written: written, read: read}
}

// TestPerfFullCycle is TestProfile_FullCycle, and says how much processor time
// and how many allocations the process needed from the start of the window, which
// is when the cycle begins its CPU profile, until the cycle has ended. The cycle
// itself says how many tasks were completed in that time. PERF_PROFILES is an
// empty directory for the profiles.
func TestPerfFullCycle(t *testing.T) {
	dir := os.Getenv("PERF_PROFILES")
	if dir == "" {
		t.Skip("PERF_PROFILES is not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/cpu.pb.gz"); err == nil {
		t.Fatalf("%s has profiles already", dir)
	}
	begun := make(chan perfCount, 1)
	go func() {
		for {
			if _, err := os.Stat(dir + "/cpu.pb.gz"); err == nil {
				begun <- perfTake(t)
				return
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	profileFullCycle(t, 0, dir)
	end := perfTake(t)
	select {
	case start := <-begun:
		t.Logf("PERF cpu_s=%.3f mallocs=%d bytes=%d written=%d read=%d", (end.cpu - start.cpu).Seconds(),
			end.mallocs-start.mallocs, end.bytes-start.bytes, end.written-start.written, end.read-start.read)
	default:
		t.Fatal("the cycle wrote no CPU profile")
	}
}
