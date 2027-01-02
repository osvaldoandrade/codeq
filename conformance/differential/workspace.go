package differential

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

const (
	// runPrefix begins the name of the directory of a run. The number of its process follows.
	runPrefix = "codeq-differential-"
	// roomForRun is how many bytes a run may have on the disk at one time. It needs less than
	// a tenth of that. One that has more does not clean up, or has a server that writes without
	// an end.
	roomForRun = 1 << 30
)

// inOwnDirectory calls run with a new directory for everything that this process writes: the
// servers that it builds, their data, and what the testing package makes. A process that is
// killed cannot remove its directory, so the next one does that.
func inOwnDirectory(run func() int) (status int, err error) {
	parent := os.TempDir()
	sweep(parent)
	if os.Getenv(ReportsVariable) == "" {
		// The files about a difference stay when the run is over.
		if err := os.Setenv(ReportsVariable, filepath.Join(parent, "codeq-differences")); err != nil {
			return 1, err
		}
	}
	dir := filepath.Join(parent, runPrefix+strconv.Itoa(os.Getpid()))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return 1, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err := os.Setenv("TMPDIR", dir); err != nil {
		return 1, err
	}
	return run(), nil
}

// sweep removes the directories of runs whose process is gone, and nothing else.
func sweep(parent string) {
	all, err := os.ReadDir(parent)
	if err != nil {
		return // the run will say so as soon as it needs the directory
	}
	for _, one := range all {
		number, ours := strings.CutPrefix(one.Name(), runPrefix)
		pid, err := strconv.Atoi(number)
		if !ours || err != nil || pid <= 0 || !one.IsDir() || pid != os.Getpid() && alive(pid) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(parent, one.Name())) // that of another user stays
	}
}

// alive reports whether there is a process with this number, also one of another user.
func alive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// within returns an error when the files below a directory have more bytes than that.
func within(dir string, most int64) error {
	var sum int64
	err := filepath.WalkDir(dir, func(_ string, one fs.DirEntry, err error) error {
		if err != nil || one.IsDir() {
			return nil //nolint:nilerr // a server removes files while this looks
		}
		if info, err := one.Info(); err == nil {
			sum += info.Size()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if sum > most {
		return fmt.Errorf("the run has %d MiB in %s, and may have %d", sum>>20, dir, most>>20)
	}
	return nil
}

// fromRoot returns a path that somebody has given in the environment. A relative one begins at
// the root of the repository, because go test runs the tests in the directory of the package.
func fromRoot(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return shipped.Path(path)
}
