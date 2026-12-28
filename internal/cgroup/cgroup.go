// Package cgroup reads the files in which Linux keeps the limits of the container
// that this process runs in, for cgroup v2 and v1. Elsewhere there are none.
package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Source locates the cgroup filesystem. Zero values select the real paths.
type Source struct {
	Root       string // default /sys/fs/cgroup
	SelfCgroup string // default /proc/self/cgroup
}

func (s Source) root() string {
	if s.Root == "" {
		return "/sys/fs/cgroup"
	}
	return s.Root
}

func (s Source) selfCgroup() string {
	if s.SelfCgroup == "" {
		return "/proc/self/cgroup"
	}
	return s.SelfCgroup
}

// V2 returns what a file of cgroup v2 says about this process. found is false when
// there is no such file.
func (s Source) V2(name string) (content string, found bool, err error) {
	return read(s.root(), s.self(""), name)
}

// V1 is V2 for a file that belongs to a controller of cgroup v1.
func (s Source) V1(controller, name string) (content string, found bool, err error) {
	return read(filepath.Join(s.root(), controller), s.self(controller), name)
}

// read takes the file of the process's own cgroup, or else the one at the root of
// the mount. In a container the root is as a rule the cgroup of the container, and
// the path of the own one leads nowhere.
func read(base, self, name string) (content string, found bool, err error) {
	paths := []string{filepath.Join(base, name)}
	if self != "" && self != "/" {
		paths = slices.Insert(paths, 0, filepath.Join(base, filepath.Clean(self), name))
	}
	for _, path := range paths {
		data, err := os.ReadFile(path) // #nosec G304 -- fixed cgroup file names under the cgroup root
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", true, fmt.Errorf("cgroup: read %s: %w", path, err)
		}
		return strings.TrimSpace(string(data)), true, nil
	}
	return "", false, nil
}

// self returns the path of this process's cgroup for a controller of v1, or for v2
// without one. /proc/self/cgroup has "0::/path" for v2 and "4:cpu,cpuacct:/path"
// for v1. A missing file yields an empty path.
func (s Source) self(controller string) string {
	data, err := os.ReadFile(s.selfCgroup())
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		parts := strings.SplitN(strings.TrimRight(line, "\n"), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if controller == "" && parts[0] == "0" && parts[1] == "" ||
			controller != "" && slices.Contains(strings.Split(parts[1], ","), controller) {
			return parts[2]
		}
	}
	return ""
}
