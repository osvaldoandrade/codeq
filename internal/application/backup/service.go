// Package backup copies everything a cluster stores while the cluster runs.
//
// The shards are captured one after the other, the first shard first, before
// anything is sent; package archive says what that order rules out. A capture
// costs a shard one entry of its log. Afterwards the backup only reads: tasks
// are created, claimed and finished as before, and the backup sees none of it.
//
// What was there at the capture stays on the disk until the backup has been
// sent, so nothing may keep one open for no reason. A node takes one at a time.
// It ends with its client, when the client stops reading, when the server stops
// and when the data volume fills up.
package backup

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Shard is a shard of the cluster as this node sees it.
type Shard interface {
	// Leader returns the ID of the node that leads the shard, or "" when this
	// node knows of none, and whether it is this node.
	Leader() (id string, here bool)
	// Capture returns the state of a shard that this node leads. The state
	// holds every write that was acknowledged before the call.
	Capture(ctx context.Context) (View, error)
}

// View is the state of a shard at one moment.
type View interface {
	// Position names the entry of the Raft log that made the last write in the
	// state. Both numbers are zero without Raft.
	Position() (index, term uint64)
	// Cluster returns the record that the cluster keeps about itself in the
	// first shard. It is empty while there is none.
	Cluster() (clusterversion.State, error)
	// Write writes the state in the form of package statestream.
	Write(w io.Writer) error
	Close() error
}

// Options configure a Service.
type Options struct {
	// Shards are all shards of the cluster, in their order.
	Shards []Shard
	// CreatedBy is the build of this node.
	CreatedBy archive.Build
	// DataFormat is the format of the data directory of this node.
	DataFormat int
	// Announce puts the backup that ctx asks for on record (auditapp.Trail). It
	// runs before anything leaves this node, and a backup that it fails for is
	// not sent. Nil keeps no record.
	Announce func(ctx context.Context) error
	// Everywhere reports whether every node of the cluster takes backups. Nil is
	// always.
	Everywhere func() bool
	// VolumeFull reports whether the data volume is so full that it takes no
	// new tasks. A backup would keep the space from coming back. Nil is never.
	VolumeFull func() bool
	// Now is the clock and Logger the log. The zero values are the real ones.
	Now    func() time.Time
	Logger *slog.Logger
}

// Service takes backups.
type Service struct {
	server context.Context
	opts   Options

	mu sync.Mutex
	// running is closed when the backup in progress ends, and nil while there
	// is none.
	running chan struct{}
}

// NewService returns the service of a node. When server ends, a backup in
// progress ends too and no other begins.
func NewService(server context.Context, opts Options) *Service {
	if opts.Announce == nil {
		opts.Announce = func(context.Context) error { return nil }
	}
	if opts.VolumeFull == nil {
		opts.VolumeFull = func() bool { return false }
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Service{server: server, opts: opts}
}

// Wait returns once nothing reads the stores for a backup any more. It is for
// the end of the server: before that another backup may begin.
func (s *Service) Wait() {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if running != nil {
		<-running
	}
}

// Leader says which node leads a shard.
type Leader struct {
	Shard  int    `json:"shard"`
	NodeID string `json:"nodeId"`
}

// SplitError refuses a backup because several nodes lead the shards. Each of
// them has only the shards it leads up to the last write.
type SplitError struct {
	Leaders []Leader
}

func (e *SplitError) Error() string { return e.describe().Error() }

// Unwrap returns the code.
func (e *SplitError) Unwrap() error { return e.describe() }

func (e *SplitError) describe() *domain.Error {
	parts := make([]string, len(e.Leaders))
	for i, l := range e.Leaders {
		parts[i] = fmt.Sprintf("shard %d by %s", l.Shard, l.NodeID)
	}
	return domain.ErrLeadershipSplit.Withf("one node has to lead every shard for a backup, and they are led by different ones (%s): transfer the leadership to one of them first",
		strings.Join(parts, ", "))
}

// Everywhere reports whether every node of the cluster takes backups. Before that a
// request must not be passed on to the leader, because the release before does not
// know it.
func (s *Service) Everywhere() bool { return s.opts.Everywhere == nil || s.opts.Everywhere() }

// Begin captures the whole cluster for the caller by. It fails before anything
// is captured when this node does not lead every shard.
//
// The backup is on record once Begin returns. The record is made after the
// capture, so the backup does not hold a record of itself without its end.
func (s *Service) Begin(ctx context.Context, by string) (*Backup, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	b := &Backup{service: s, began: s.opts.Now()}
	if err := b.capture(ctx); err != nil {
		b.Close()
		return nil, err
	}
	if err := s.opts.Announce(ctx); err != nil {
		b.Close()
		return nil, fmt.Errorf("put the backup on record: %w", err)
	}
	s.opts.Logger.Info("backup started", "event", "codeq_backup_started", "clusterId", b.manifest.ClusterID, "shards", len(b.views), "by", by)
	return b, nil
}

// enter makes this the backup in progress.
func (s *Service) enter() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.interrupted(); err != nil {
		return err
	}
	if s.running != nil {
		return domain.ErrBackupInProgress
	}
	s.running = make(chan struct{})
	return nil
}

func (s *Service) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.running)
	s.running = nil
}

// The reasons of this node to end a backup.
var (
	errStopping   = domain.ErrLeaderUnavailable.Withf("the node is stopping; repeat the request shortly")
	errVolumeFull = domain.ErrStorageCapacity.Withf("the data volume is above its admission threshold, and a backup would keep space in use until it ends")
)

// interrupted returns the reason why no backup may run now.
func (s *Service) interrupted() error {
	switch {
	case s.server.Err() != nil:
		return errStopping
	case s.opts.VolumeFull():
		return errVolumeFull
	default:
		return nil
	}
}

// requireLeadership returns nil when this node leads every shard.
func (s *Service) requireLeadership() error {
	leaders := make([]Leader, len(s.opts.Shards))
	everywhere := true
	for i, shard := range s.opts.Shards {
		id, here := shard.Leader()
		if id == "" && !here {
			return domain.ErrLeaderUnavailable.Withf("shard %d has no leader now; repeat the request shortly", i)
		}
		leaders[i] = Leader{Shard: i, NodeID: id}
		everywhere = everywhere && here
	}
	switch {
	case everywhere:
		return nil
	case slices.ContainsFunc(leaders, func(l Leader) bool { return l.NodeID != leaders[0].NodeID }):
		return &SplitError{Leaders: leaders}
	case s.Everywhere(): // the leadership has moved since the request was passed on, or not
		return domain.ErrLeaderUnavailable.Withf("%s leads every shard: repeat the request there or shortly", leaders[0].NodeID)
	default:
		return domain.ErrLeaderUnavailable.Withf("%s leads every shard: ask that node for the backup. The others pass the request on from cluster version %d on, "+
			"which comes by itself once every node runs a build that supports it, unless raft.maxClusterVersion holds it back (docs/upgrading.md)",
			leaders[0].NodeID, clusterversion.ClusterBackup.Since())
	}
}
