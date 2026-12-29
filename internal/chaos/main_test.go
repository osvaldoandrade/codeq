//go:build chaos && unix

package chaos

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var (
	flagDuration  = flag.Duration("chaos.duration", 20*time.Second, "how long each scenario injects faults under load")
	flagSeed      = flag.Uint64("chaos.seed", 1, "seed of the workload and of the fault schedule")
	flagRecovery  = flag.Duration("chaos.recovery", 15*time.Second, "longest time from a fault to the next acknowledged write (I6)")
	flagArtifacts = flag.String("chaos.artifacts", "", "directory for the working files of the scenarios; a failed scenario leaves its history, final state and node logs there (default: a temporary directory)")
	flagServer    = flag.String("chaos.server", "", "server binary to test instead of building ./cmd/server")
	flagRace      = flag.Bool("chaos.race", false, "build the server with the race detector")
	flagKeep      = flag.Bool("chaos.keep", false, "keep the working files of scenarios that pass")
	flagRate      = flag.Int("chaos.rate", 300, "most requests per second the harness sends, all clients together (0: no limit)")
	flagLatency   = flag.Duration("chaos.latency", 5*time.Millisecond, "delay of every link between two nodes, in each direction, when no fault is injected")
	flagReport    = flag.String("chaos.report", "", "file that gets a row of a Markdown table for every scenario: its seed, how long it injected faults, operations, tasks, faults and how it ended")
	flagVolumes   = flag.String("chaos.volumes", "", "three directories, each the mount point of a small volume of its own, separated by commas: the data directories of the scenarios that fill a disk, which are skipped without them")
)

// serverPackage is what the harness builds and runs as a node.
const serverPackage = "github.com/osvaldoandrade/codeq/cmd/server"

// work holds what every scenario of this process shares: the directory of
// the server binary and the default root of the scenarios' working files.
var work struct {
	binDir string
	root   string
	err    error
}

var build struct {
	once sync.Once
	path string
	err  error
}

func TestMain(m *testing.M) {
	flag.Parse()
	work.binDir, work.err = os.MkdirTemp("", "codeq-chaos-bin-")
	if work.err == nil {
		work.root, work.err = os.MkdirTemp("", "codeq-chaos-")
	}
	code := m.Run()
	_ = os.RemoveAll(work.binDir)
	// Failed scenarios keep their files; the root goes only when empty.
	_ = os.Remove(work.root)
	os.Exit(code)
}

// serverBinary returns the server binary under test, building it on first
// use. Every scenario runs the same file, so a node restarted late in a run
// is the build that started it.
func serverBinary(t *testing.T) string {
	t.Helper()
	build.once.Do(func() {
		if *flagServer != "" {
			build.path, build.err = filepath.Abs(*flagServer)
			return
		}
		if build.err = work.err; build.err != nil {
			return
		}
		build.path = filepath.Join(work.binDir, serverName)
		args := []string{"build", "-o", build.path}
		if *flagRace {
			args = append(args, "-race")
		}
		started := time.Now()
		out, err := exec.Command("go", append(args, serverPackage)...).CombinedOutput()
		if err != nil {
			build.err = fmt.Errorf("go %v: %w\n%s", args, err, out)
			return
		}
		t.Logf("built %s in %s (race detector: %t)", serverPackage, time.Since(started).Round(time.Millisecond), *flagRace)
	})
	if build.err != nil {
		t.Fatalf("server binary: %v", build.err)
	}
	return build.path
}
