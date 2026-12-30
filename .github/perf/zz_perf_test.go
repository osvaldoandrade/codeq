//go:build bench && unix

package bench

// Not part of the repository. The workflow of the branch trial/perf-full copies
// this file into internal/bench of each build that it measures.

import (
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// perfCount is what the process has used up to one moment.
type perfCount struct {
	cpu            time.Duration
	mallocs, bytes uint64
}

func perfTake(t *testing.T) perfCount {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return perfCount{cpu: time.Duration(usage.Utime.Nano() + usage.Stime.Nano()), mallocs: mem.Mallocs, bytes: mem.TotalAlloc}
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
		t.Logf("PERF cpu_s=%.3f mallocs=%d bytes=%d", (end.cpu - start.cpu).Seconds(), end.mallocs-start.mallocs, end.bytes-start.bytes)
	default:
		t.Fatal("the cycle wrote no CPU profile")
	}
}
