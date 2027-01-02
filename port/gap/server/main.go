// Command server is cmd/server for port/gap/measure.sh: it writes its coverage while it runs.
//
// A process writes its coverage when it ends, and one that is killed never does. Most of what
// the scenarios of internal/chaos reach is in nodes that they kill. So this server writes its
// counters every second as well, to GOCOVERDIR.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/coverage"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

func main() {
	if dir := os.Getenv("GOCOVERDIR"); dir != "" {
		go writeCounters(dir, time.Now().UnixNano())
	}
	buildinfo.Stamp("", "", "")
	server.Main()
}

// writeCounters replaces one file again and again: the counters only ever grow.
func writeCounters(dir string, started int64) {
	for range time.Tick(time.Second) {
		if err := replaceCounters(dir, started); err != nil {
			fmt.Fprintln(os.Stderr, "gap: the counters are not written:", err)
			return
		}
	}
}

// replaceCounters leaves either the old file or the new one, whenever the process is killed.
func replaceCounters(dir string, started int64) error {
	// The runtime has written what the counters are for when the process began. The name of
	// that file says which program they belong to.
	described, err := filepath.Glob(filepath.Join(dir, "covmeta.*"))
	if err != nil {
		return err
	}
	if len(described) != 1 {
		return fmt.Errorf("%s describes %d programs, want this one", dir, len(described))
	}
	program := strings.TrimPrefix(filepath.Ext(described[0]), ".")
	next := filepath.Join(dir, fmt.Sprintf("next.%d", os.Getpid()))
	// #nosec G304 G703 -- the one who measures chooses GOCOVERDIR
	file, err := os.Create(next)
	if err != nil {
		return err
	}
	if err := coverage.WriteCounters(file); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	counters := filepath.Join(dir, fmt.Sprintf("covcounters.%s.%d.%d", program, os.Getpid(), started))
	// #nosec G703 -- as above
	return os.Rename(next, counters)
}
