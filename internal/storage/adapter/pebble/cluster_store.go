package pebble

import (
	"context"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// clusterKey holds the record a cluster keeps about itself, in the first
// shard. '_' sorts before the lowercase letter every other key of the
// replicated range starts with, so a snapshot lists the record first and a
// node can judge the snapshot before it stores any of it (raft.KeyGuard).
const clusterKey = statestream.ClusterKey

// ClusterKey returns the key of the cluster record.
func ClusterKey() []byte { return []byte(clusterKey) }

// ClusterStore reads and raises the cluster record. A node without Raft is a
// cluster of its own and keeps the record too: an older build that is started
// on its directory can then tell that it does not know the data.
type ClusterStore struct {
	db        *DB
	replicate func(value []byte, epoch uint64) error
}

// NewClusterStore returns the store of the record that lives in db, the first
// shard. replicate writes the value of ClusterKey on every member of a Raft
// cluster, in the leadership epoch only (raft.DB.SetGuarded). It is nil on a
// node without Raft, which writes to db.
func NewClusterStore(db *DB, replicate func(value []byte, epoch uint64) error) *ClusterStore {
	return &ClusterStore{db: db, replicate: replicate}
}

// Load returns the record as this node holds it. found is false while the
// cluster has none. It may run while the DB closes and then fails with
// ErrClosed.
func (s *ClusterStore) Load() (state clusterversion.State, found bool, err error) {
	var value []byte
	if !s.db.runOpen(func() { value, err = s.db.Get(ClusterKey()) }) {
		return clusterversion.State{}, false, ErrClosed
	}
	if errors.Is(err, ErrNotFound) {
		return clusterversion.State{}, false, nil
	}
	if err != nil {
		return clusterversion.State{}, false, fmt.Errorf("read the cluster record: %w", err)
	}
	state, err = clusterversion.DecodeState(value)
	return state, err == nil, err
}

// Raise writes the record at version to, or at its own when that is higher.
// A cluster without a record gets one under newID. The read and the write
// belong to one leadership: the record is read once this node holds what the
// earlier leaders committed, and the write is refused if another node may
// have led in between. Otherwise a cluster could get a second ID, and its
// members would take each other for strangers.
func (s *ClusterStore) Raise(ctx context.Context, to clusterversion.Version, newID string) error {
	epoch, err := s.db.currentLeadership(ctx)
	if err != nil {
		return fmt.Errorf("raise the cluster version: %w", err)
	}
	state, found, err := s.Load()
	if err != nil {
		return err
	}
	if !found {
		state.ID = newID
	}
	state.Version = max(state.Version, to)
	if err := s.write(state.Encode(), epoch); err != nil {
		return fmt.Errorf("write the cluster record: %w", err)
	}
	return nil
}

// write replicates the record. Without Raft it is synced whatever the
// store's own setting is: it is written once per upgrade.
func (s *ClusterStore) write(value []byte, epoch uint64) error {
	if s.replicate != nil {
		return s.replicate(value, epoch)
	}
	return s.db.db.Set(ClusterKey(), value, pebbledb.Sync)
}
