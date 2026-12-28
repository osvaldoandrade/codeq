package cgroup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A machine has either of the two versions, or both side by side.
func TestSource(t *testing.T) {
	const self = "4:cpu,cpuacct:/docker/one\n3:memory:/docker/two\n0::/system.slice/codeq.service\n"
	files := map[string]string{
		"system.slice/codeq.service/cpu.max":     "own\n",
		"cpu.max":                                "of the root\n",
		"memory.max":                             "of the root\n",
		"cpu/docker/one/cpu.cfs_quota_us":        "own\n",
		"cpu/cpu.cfs_quota_us":                   "of the root\n",
		"memory/memory.limit_in_bytes":           "of the root\n",
		"system.slice/codeq.service/dir/ignored": "",
	}
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list := filepath.Join(root, "self")
	if err := os.WriteFile(list, []byte(self), 0o600); err != nil {
		t.Fatal(err)
	}
	on, inside := Source{Root: root, SelfCgroup: list}, Source{Root: root, SelfCgroup: filepath.Join(root, "absent")}

	type file struct {
		of         Source
		controller string // of v1, none for v2
		name       string
	}
	for what, c := range map[string]struct {
		file
		want string // none when there is no such file
	}{
		"v2, the own cgroup":            {file{on, "", "cpu.max"}, "own"},
		"v2, not in the own cgroup":     {file{on, "", "memory.max"}, "of the root"},
		"v2, in a container":            {file{inside, "", "cpu.max"}, "of the root"},
		"v1, one of two controllers":    {file{on, "cpu", "cpu.cfs_quota_us"}, "own"},
		"v1, not in the own cgroup":     {file{on, "memory", "memory.limit_in_bytes"}, "of the root"},
		"v1, in a container":            {file{inside, "cpu", "cpu.cfs_quota_us"}, "of the root"},
		"v2, a file that is not there":  {file{on, "", "pids.max"}, ""},
		"v1, a controller nobody knows": {file{on, "pids", "pids.max"}, ""},
	} {
		content, found, err := c.of.V2(c.name)
		if c.controller != "" {
			content, found, err = c.of.V1(c.controller, c.name)
		}
		if err != nil || content != c.want || found != (c.want != "") {
			t.Errorf("%s: %q, %t, %v; want %q", what, content, found, err, c.want)
		}
	}

	if _, found, err := on.V2("dir"); err == nil || !found || !strings.Contains(err.Error(), "dir") {
		t.Errorf("a file that cannot be read: found %t, %v", found, err)
	}
}

// Without anything set it looks where Linux has the files.
func TestSourceByDefault(t *testing.T) {
	var s Source
	if s.root() != "/sys/fs/cgroup" || s.selfCgroup() != "/proc/self/cgroup" {
		t.Errorf("it looks at %s and %s", s.root(), s.selfCgroup())
	}
}
