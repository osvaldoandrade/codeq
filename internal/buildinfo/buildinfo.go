// Package buildinfo says which build is running: the version, the commit and
// the build time that the linker gave a main package, and the Go version.
// The server reports it on GET /version and in the codeq_build_info metric;
// the CLI prints it for `codeq version`.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

const (
	// DevVersion is the version of a binary built without a version stamp.
	DevVersion = "dev"
	// Unknown stands for a commit or a build time the binary does not know.
	Unknown = "unknown"
)

// Settings `go build` records for a binary built inside a checkout.
const (
	settingRevision = "vcs.revision"
	settingModified = "vcs.modified"
)

// Info describes the build of the running binary. Its JSON form is the body
// of GET /version.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuiltAt   string `json:"builtAt"`
	GoVersion string `json:"goVersion"`
}

// String is the one-line form the CLI prints and the server logs at startup.
func (i Info) String() string {
	return fmt.Sprintf("%s (commit %s, built %s, %s)", i.Version, i.Commit, i.BuiltAt, i.GoVersion)
}

var (
	mu      sync.RWMutex
	stamped Info
)

// readBuildInfo reads what the Go toolchain embedded; tests replace it.
var readBuildInfo = debug.ReadBuildInfo

// Stamp records the values the linker set in a main package:
//
//	-ldflags "-X main.version=... -X main.commit=... -X main.builtAt=..."
//
// An empty value means the binary was built without it. Each main calls
// Stamp first, before anything reads the build.
func Stamp(version, commit, builtAt string) {
	mu.Lock()
	defer mu.Unlock()
	stamped = Info{
		Version: strings.TrimSpace(version),
		Commit:  strings.TrimSpace(commit),
		BuiltAt: strings.TrimSpace(builtAt),
	}
}

// Get returns the build of the running binary. A value that was not stamped
// falls back: the version to "dev", the commit to the VCS revision the Go
// toolchain embedded, and whatever is still missing to "unknown".
func Get() Info {
	mu.RLock()
	info := stamped
	mu.RUnlock()
	if info.Version == "" {
		info.Version = DevVersion
	}
	if info.Commit == "" {
		info.Commit = vcsRevision()
	}
	if info.BuiltAt == "" {
		info.BuiltAt = Unknown
	}
	info.GoVersion = runtime.Version()
	return info
}

// vcsRevision is the commit `go build` recorded for a binary built inside a
// checkout. A tree with local changes is marked, so such a build is never
// taken for the commit it started from.
func vcsRevision() string {
	build, ok := readBuildInfo()
	if !ok {
		return Unknown
	}
	revision, modified := "", false
	for _, setting := range build.Settings {
		switch setting.Key {
		case settingRevision:
			revision = setting.Value
		case settingModified:
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return Unknown
	}
	if modified {
		return revision + "-dirty"
	}
	return revision
}
