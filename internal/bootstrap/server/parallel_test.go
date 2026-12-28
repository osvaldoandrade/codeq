package server

import (
	"flag"
	"os"
	"runtime"
	"strconv"
	"testing"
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
//   - none of them, if it is short, needs a quiet machine or does set or compare something
//     of the process. Go runs these tests first, one after the other, and nothing else
//     meanwhile.
const (
	// testsAtOnce is how many tests run side by side unless -parallel says otherwise.
	// They need far less than a processor each.
	testsAtOnce = 12
	// clustersAtOnce is how many of them can have a cluster. A machine that is too busy
	// keeps leaders from sending their heartbeats in time, and a lost lead makes a test
	// about something else fail.
	clustersAtOnce = 6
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
