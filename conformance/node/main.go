package node

import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

const (
	// testsAtOnce is how many tests of a package run side by side unless -parallel says
	// otherwise. Most of them wait, for a lease or for the next second of a schedule, and
	// need far less than a processor.
	testsAtOnce = 12
	// clustersAtOnce is how many of them can have a cluster. A machine that is too busy
	// keeps leaders from sending their heartbeats in time, and a lost lead makes a test
	// about something else fail.
	clustersAtOnce = 6
)

// Main runs the tests of a package, from its TestMain, and removes the server that was built
// for them.
func Main(m *testing.M) {
	// The flags are not parsed yet, so this is the default and -parallel wins.
	if err := flag.Set("test.parallel", strconv.Itoa(max(testsAtOnce, runtime.GOMAXPROCS(0)))); err != nil {
		panic(err)
	}
	status := m.Run()
	if os.Getenv(BinaryVariable) == "" {
		if path, err := binary(); err == nil {
			_ = os.RemoveAll(filepath.Dir(path))
		}
	}
	os.Exit(status)
}

var clusterPlaces = make(chan struct{}, clustersAtOnce)

// Parallel is t.Parallel for a test that runs several nodes. It waits for one of the places
// for clusters, which the test has until it ends.
func Parallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	clusterPlaces <- struct{}{}
	t.Cleanup(func() { <-clusterPlaces })
}
