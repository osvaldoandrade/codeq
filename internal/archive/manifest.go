package archive

import (
	"fmt"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

// FormatVersion is the version of the archive that this build writes, and the
// only one it reads. It is raised for every change that a reader of the version
// before would get wrong. A field that a reader may ignore can be added to the
// manifest without.
const FormatVersion = 1

// PartSize is how much of the stream of a shard one entry of the archive has.
const PartSize = 4 << 20

// The names of the entries.
const (
	versionName  = "codeq-backup"
	manifestName = "manifest.json"
)

func partName(shard, part int) string { return fmt.Sprintf("shard-%d.snap.%06d", shard, part) }

// Manifest says what an archive holds. It is the last entry.
type Manifest struct {
	FormatVersion int `json:"formatVersion"`
	// CreatedBy is the build of the node that wrote the archive.
	CreatedBy Build `json:"createdBy"`
	// ClusterID and ClusterVersion are what the cluster record says, which the
	// stream of the first shard begins with. The cluster that starts from the
	// archive gets an ID of its own and keeps the version.
	ClusterID      string                 `json:"clusterId"`
	ClusterVersion clusterversion.Version `json:"clusterVersion"`
	// DataFormatVersion is the format of the data directory the state is from
	// (datadir.FormatVersion).
	DataFormatVersion int `json:"dataFormatVersion"`
	// NumShards is how many shards the cluster has. A task is stored in the
	// shard its ID leads to, so a restore cannot change it.
	NumShards int     `json:"numShards"`
	Shards    []Shard `json:"shards"`
}

// Build names a release.
type Build struct {
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
}

func (b Build) String() string {
	if b.Commit == "" {
		return b.Version
	}
	return b.Version + " (" + b.Commit + ")"
}

// Shard describes the state of one shard.
type Shard struct {
	Index int `json:"index"`
	// CapturedAt is when the capture of the shard began. The stream has every
	// write that was acknowledged before.
	CapturedAt time.Time `json:"capturedAt"`
	// AppliedIndex and Term name the entry of the Raft log that made the last
	// write in the state. Both are zero without Raft, and while nothing was
	// written.
	AppliedIndex uint64 `json:"appliedIndex,omitempty"`
	Term         uint64 `json:"term,omitempty"`
	// Bytes and SHA256 are those of the stream, all parts together.
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// CapturedAt is when the capture began. The archive has every write to any
// shard that was acknowledged before.
func (m Manifest) CapturedAt() time.Time {
	if len(m.Shards) == 0 {
		return time.Time{}
	}
	return m.Shards[0].CapturedAt
}

// Bytes is the length of all streams together.
func (m Manifest) Bytes() int64 {
	total := int64(0)
	for _, s := range m.Shards {
		total += s.Bytes
	}
	return total
}
