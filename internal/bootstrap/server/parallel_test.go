package server

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Most tests of this package wait: for an election, for a lease to end, for the next
// second of a schedule. They can do so side by side if they share nothing. What all of
// them share is the process: the default Prometheus registry, the package variables that
// are hooks for tests, the mode of gin, the tracer provider and the environment. So the
// first line of a test is
//
//   - t.Parallel, if it runs one server, sets nothing of the process and compares no
//     metric of the default registry,
//   - parallelCluster, if the same is true and it runs several nodes,
//   - inOwnProcess, if it does set or compare something of the process,
//   - none of them, if it is short or needs a quiet machine. Go runs these tests first,
//     one after the other. Meanwhile there is only what idlesInOwnProcess has started.
const (
	// testsAtOnce is how many tests run side by side unless -parallel says otherwise.
	// They need far less than a processor each.
	testsAtOnce = 12
	// clustersAtOnce is how many of them can have a cluster. A machine that is too busy
	// keeps leaders from sending their heartbeats in time, and a lost lead makes a test
	// about something else fail.
	clustersAtOnce = 6
	// ownProcess is the variable that names the test a process was started for.
	ownProcess = "CODEQ_TEST_OWN_PROCESS"
)

func TestMain(m *testing.M) {
	// The flags are not parsed yet, so this is the default and -parallel wins.
	if err := flag.Set("test.parallel", strconv.Itoa(max(testsAtOnce, runtime.GOMAXPROCS(0)))); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

var clusterPlaces = make(chan struct{}, clustersAtOnce)

// parallelCluster is t.Parallel for a test that runs several nodes. It waits for one of
// the places for clusters, which the test has until it ends.
func parallelCluster(t *testing.T) {
	t.Helper()
	t.Parallel()
	clusterPlaces <- struct{}{}
	t.Cleanup(func() { <-clusterPlaces })
}

// inOwnProcess runs a test beside the others in a process of its own, and reports that it
// is done. In that process it reports false, and the test goes on there:
//
//	if inOwnProcess(t) {
//		return
//	}
func inOwnProcess(t *testing.T) (done bool) {
	t.Helper()
	if os.Getenv(ownProcess) == t.Name() {
		return false
	}
	parallelCluster(t)
	startProcess(t).wait(t)
	return true
}

// idlesInOwnProcess is inOwnProcess for a test that waits for a minute and does nothing
// else. Its process starts at once, beside the tests that run one after the other.
func idlesInOwnProcess(t *testing.T) (done bool) {
	t.Helper()
	if os.Getenv(ownProcess) == t.Name() {
		return false
	}
	p := startProcess(t)
	t.Parallel()
	p.wait(t)
	return true
}

// testProcess runs one test.
type testProcess struct {
	*exec.Cmd
	output bytes.Buffer
	// covered is where go test looks for the coverage of the package, and own where
	// this process leaves its part. Both are empty without -cover.
	covered, own string
}

func startProcess(t *testing.T) *testProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	asked := func(name string) string { return flag.Lookup(name).Value.String() }
	_, subtests, _ := strings.Cut(asked("test.run"), "/")
	args := []string{
		"-test.run=^" + t.Name() + "$/" + subtests, "-test.v", "-test.paniconexit0",
		"-test.short=" + asked("test.short"), "-test.cpu=" + strconv.Itoa(runtime.GOMAXPROCS(0)),
	}
	if end, ok := t.Deadline(); ok {
		// It gives up first, so that its stacks are in the report.
		args = append(args, "-test.timeout="+(time.Until(end)-5*time.Second).String())
	}
	p := &testProcess{covered: asked("test.gocoverdir")}
	if p.covered != "" {
		p.own = filepath.Join(p.covered, t.Name())
		if err := os.MkdirAll(p.own, 0o750); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-test.gocoverdir="+p.own)
	}
	p.Cmd = exec.CommandContext(t.Context(), exe, args...)
	p.Env = append(os.Environ(), ownProcess+"="+t.Name())
	p.Stdout, p.Stderr = &p.output, &p.output
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	return p
}

// wait fails the test if it has failed in the process.
func (p *testProcess) wait(t *testing.T) {
	t.Helper()
	if err := p.Wait(); err != nil || !bytes.Contains(p.output.Bytes(), []byte("--- PASS: "+t.Name()+" (")) {
		t.Fatalf("in a process of its own: %v\n%s", err, &p.output)
	}
	if testing.Verbose() {
		t.Logf("in a process of its own:\n%s", &p.output)
	}
	if p.covered != "" {
		addCoverage(t, p.own, p.covered)
	}
}

// addCoverage adds what another process has covered to the coverage of this one. When its
// last test has ended, a test binary sums up all counters in the directory that go test
// gave it, but not those in a directory below. They get there when they are complete.
func addCoverage(t *testing.T, from, to string) {
	t.Helper()
	counters, err := filepath.Glob(filepath.Join(from, "covcounters.*"))
	if len(counters) == 0 {
		t.Fatalf("the other process has left no coverage counters in %s (%v)", from, err)
	}
	for _, file := range counters {
		err = errors.Join(err, os.Rename(file, filepath.Join(to, filepath.Base(file))))
	}
	if err != nil {
		t.Fatal(err)
	}
}
