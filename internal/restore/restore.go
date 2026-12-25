package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// Options say what to restore, and where to.
type Options struct {
	// From is the file with the backup, and DataDir the directory to write.
	From, DataDir string
	// Build is the version of this build, and Versions are the cluster versions
	// it can run at.
	Build    string
	Versions clusterversion.Range
	// Sizes are those of the stores. One is open at a time.
	Sizes pebblestore.Options
	// Progress is told what the restore does next. Nil tells nobody.
	Progress func(step string)
}

// Result says what a restore has written.
type Result struct {
	// Backup describes the backup. Its ClusterID is the cluster it was taken of.
	Backup archive.Manifest
	// ClusterID is the ID of the new cluster.
	ClusterID string
}

// Run writes the data directory of one node from a backup. When it refuses the
// backup or the directory, nothing is written. After any other error the
// directory holds a part of the backup, which no server starts with, and Run can
// be repeated.
func Run(ctx context.Context, opts Options) (Result, error) {
	if opts.Progress == nil {
		opts.Progress = func(string) {}
	}
	file, err := os.Open(opts.From)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = file.Close() }()

	opts.Progress("checking " + opts.From)
	m, err := archive.Verify(ctx, file)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", opts.From, err)
	}
	if err := opts.supports(m); err != nil {
		return Result{}, err
	}
	w := writer{opts: opts, backup: m, clusterID: uuid.NewString()}
	if err := w.directory(ctx, file); err != nil {
		return Result{}, err
	}
	return Result{Backup: m, ClusterID: w.clusterID}, nil
}

// errChanged reports a file that was another one the second time.
var errChanged = errors.New("the backup has changed while it was read")

// supports refuses a backup that a server of this build could not start with.
func (o Options) supports(m archive.Manifest) error {
	unsupported := UnsupportedError{WrittenBy: m.CreatedBy.Version, Later: true}
	var version *clusterversion.UnsupportedError
	switch {
	case m.DataFormatVersion > datadir.FormatVersion:
		unsupported.Reason = fmt.Sprintf("its data has format %d and this build knows %d at most", m.DataFormatVersion, datadir.FormatVersion)
	case !errors.As(o.Versions.Check(m.ClusterVersion), &version):
		return nil
	case version.Cluster > version.Build.Max:
		unsupported.Reason = fmt.Sprintf("its cluster is at version %d and this build supports %d at most", version.Cluster, version.Build.Max)
	default:
		unsupported.Reason = fmt.Sprintf("its cluster is at version %d and this build needs at least %d", version.Cluster, version.Build.Min)
		unsupported.Later = false
	}
	return &unsupported
}

// UnsupportedError refuses a backup of a cluster that this build cannot run.
type UnsupportedError struct {
	// Reason says what this build does not support.
	Reason string
	// WrittenBy is the release that wrote the backup, which can restore it.
	WrittenBy string
	// Later is set when the releases after that one can restore it too.
	Later bool
}

func (e *UnsupportedError) Error() string {
	if e.Later {
		return fmt.Sprintf("this build cannot run what the backup holds, %s: restore it with codeQ %s, which wrote it, or with a later release",
			e.Reason, e.WrittenBy)
	}
	return fmt.Sprintf("this build cannot run what the backup holds, %s: restore it with codeQ %s, which wrote it, and upgrade from there "+
		"one minor release at a time (docs/upgrading.md)", e.Reason, e.WrittenBy)
}

// writer fills the stores of the directory.
type writer struct {
	opts   Options
	backup archive.Manifest
	// clusterID is the ID of the new cluster.
	clusterID string
}

// directory fills the data directory from file, which was verified.
func (w writer) directory(ctx context.Context, file io.ReadSeeker) error {
	dir, err := begin(w.opts.DataDir)
	if err != nil {
		return err
	}
	defer dir.release()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	again, err := archive.Read(ctx, file, w.shard)
	if err == nil && !reflect.DeepEqual(again, w.backup) {
		err = errChanged
	}
	if err == nil {
		err = dir.finish()
	}
	if err != nil {
		return fmt.Errorf("restore %s into %s: %w", w.opts.From, w.opts.DataDir, err)
	}
	return nil
}

// shard creates the store of a shard with the entries of the backup.
func (w writer) shard(index int, entries statestream.Entries) (err error) {
	shards := w.backup.NumShards
	if index >= shards {
		return errChanged
	}
	w.opts.Progress(fmt.Sprintf("writing shard %d of %d", index+1, shards))
	store := w.opts.Sizes
	store.Path = datadir.ShardPath(w.opts.DataDir, shards, index)
	db, err := pebblestore.Open(store)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := statecopy.Load(entries, db.Writer(), theUsers); err != nil {
		return err
	}
	if index == 0 {
		record := clusterversion.State{ID: w.clusterID, Version: w.backup.ClusterVersion}
		if err := db.Writer().Set(pebblestore.ClusterKey(), record.Encode()); err != nil {
			return fmt.Errorf("write the cluster record: %w", err)
		}
	}
	marker := datadir.Marker{NumShards: shards, ShardIndex: index, ClusterID: w.clusterID, CreatedBy: w.opts.Build}
	captured := w.backup.Shards[index]
	from := datadir.Restored{ClusterID: w.backup.ClusterID, Index: captured.AppliedIndex, Term: captured.Term}
	if err := datadir.MarkRestored(db.Writer(), db.OpenMarks(), marker, from); err != nil {
		return err
	}
	return db.Writer().Sync(func() {})
}

// theUsers reports whether a key of the backup belongs to the users and not to
// the cluster it was taken of.
func theUsers(key []byte) bool { return !pebblestore.DescribesCluster(key) }
