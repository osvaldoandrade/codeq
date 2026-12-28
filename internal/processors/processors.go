// Package processors keeps a node at work while its stores wait for the disk.
//
// GOMAXPROCS is the number of threads that run Go code at the same time. A
// goroutine that syncs a file occupies one of them until the runtime notices,
// which can take 10 ms. Stores that sync every commit can occupy them all, and
// then nothing else runs although the processors are idle. A store has one
// sync of its log in progress at a time, so one thread more than stores leaves
// one free (docs/performance.md, "Several shards").
//
// A process with a CPU limit is left alone. It is stopped when it has used up
// its share, and more threads use it up sooner. There a higher value can cost
// more than it gives.
package processors

import (
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/cgroup"
)

// interval is how often a node looks again, because the CPU limit of a
// container can change while it runs.
const interval = 30 * time.Second

const (
	variable = "GOMAXPROCS"
	event    = "codeq_gomaxprocs" // of the line in the log
)

// Why GOMAXPROCS has its value, as the log says it.
const (
	setByOperator = "GOMAXPROCS comes from the environment"
	leftToGo      = "GOMAXPROCS is the default of Go"
	leftToLimit   = "GOMAXPROCS is the default of Go for the CPU limit. There are at least as many shards, and all of them can wait for the disk at once. " +
		"A higher value in the environment helps some nodes and slows others down (docs/performance.md)"
	raised = "GOMAXPROCS is one more than the number of shards, because all of them can wait for the disk at once"
)

// node is what the choice depends on.
type node struct {
	shards int
	// syncs is whether every commit waits for the disk.
	syncs bool
	// operator is whether the environment sets GOMAXPROCS.
	operator bool
	// own is the value without this package.
	own int
	// cpus is the number of processors that the process can run on.
	cpus int
	// limit is the CPU limit of the container in processors, 0 without one.
	limit float64
}

// limited reports whether the container stops the process before it has used up its
// processors. The value that Go chooses does not always show that: Go rounds the
// limit up and makes at least 2 of it. It shows a limit that limitOf cannot find.
func (n node) limited() bool {
	return n.own < n.cpus || n.limit > 0 && n.limit < float64(n.cpus)
}

// choose returns the GOMAXPROCS of the node, and why.
func (n node) choose() (value int, why string) {
	switch {
	case n.operator:
		return n.own, setByOperator
	case !n.syncs || n.shards < 2 || n.shards < n.own:
		return n.own, leftToGo
	case n.limited():
		return n.own, leftToLimit
	default:
		return n.shards + 1, raised
	}
}

// process is what this package needs of the Go runtime and the container.
type process struct {
	gomaxprocs func(n int) int
	setDefault func()
	numCPU     func() int
	cpuLimit   func() float64
}

// keeper holds what the last look at the node has led to.
type keeper struct {
	node
	process
	logger *slog.Logger
	value  int
	why    string
}

// Keep chooses GOMAXPROCS for a node with so many shards and logs the value
// with its reason. syncs is whether every commit waits for the disk. A value in
// the environment wins.
//
// It looks again every 30 seconds. stop ends that and leaves GOMAXPROCS to Go.
func Keep(logger *slog.Logger, shards int, syncs bool) (stop func()) {
	limit := func() float64 { return limitOf(cgroup.Source{}) }
	return keep(&keeper{
		node:    node{shards: shards, syncs: syncs, operator: inEnvironment()},
		process: process{runtime.GOMAXPROCS, runtime.SetDefaultGOMAXPROCS, runtime.NumCPU, limit},
		logger:  logger,
	})
}

// inEnvironment reports whether the environment sets GOMAXPROCS. Go ignores
// everything but a positive number.
func inEnvironment() bool {
	n, err := strconv.ParseInt(os.Getenv(variable), 10, 32)
	return err == nil && n > 0
}

func keep(k *keeper) (stop func()) {
	k.look()
	if k.operator || !k.syncs || k.shards < 2 {
		return func() {} // no CPU limit changes the choice
	}
	done := make(chan struct{})
	var looking sync.WaitGroup
	looking.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				k.look()
			case <-done:
				return
			}
		}
	})
	return func() {
		close(done)
		looking.Wait()
		k.release()
	}
}

// look chooses again and logs the choice when it is a new one.
func (k *keeper) look() {
	k.release()
	k.own, k.cpus, k.limit = k.gomaxprocs(0), k.numCPU(), k.cpuLimit()
	value, why := k.choose()
	if why == raised {
		k.gomaxprocs(value)
	}
	if value == k.value && why == k.why {
		return
	}
	k.value, k.why = value, why
	attrs := []any{"event", event, "gomaxprocs", value, "cpus", k.cpus, "shards", k.shards}
	if why == leftToLimit {
		attrs = append(attrs, "try", variable+"="+strconv.Itoa(k.shards+1))
	}
	k.logger.Info(why, attrs...)
}

// release leaves a raised GOMAXPROCS to Go. After a call that sets it, Go no
// longer follows the CPU limit until it is told to.
func (k *keeper) release() {
	if k.why == raised {
		k.setDefault()
	}
}
