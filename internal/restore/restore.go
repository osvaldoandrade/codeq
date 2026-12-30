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
	// Build is the version of this build.
	Build string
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
	if err := supports(m); err != nil {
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

// supports refuses a backup whose data has another format than the one this
// build reads and writes.
func supports(m archive.Manifest) error {
	if m.DataFormatVersion != datadir.FormatVersion {
		return &UnsupportedError{Found: m.DataFormatVersion, WrittenBy: m.CreatedBy.Version}
	}
	return nil
}

// UnsupportedError refuses a backup whose data has another format than the one
// this build reads and writes.
type UnsupportedError struct {
	// Found is the data format of the backup.
	Found int
	// WrittenBy is the release that wrote the backup, which can restore it.
	WrittenBy string
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("the backup holds data format %d, written by codeQ %s, and this build reads and writes data format %d only. "+
		"Nothing is converted: restore it with the release that wrote it", e.Found, e.WrittenBy, datadir.FormatVersion)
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
	if err := datadir.MarkRestored(db.Writer(), marker, from); err != nil {
		return err
	}
	return db.Writer().Sync(func() {})
}

// theUsers reports whether a key of the backup belongs to the users and not to
// the cluster it was taken of.
func theUsers(key []byte) bool { return !pebblestore.DescribesCluster(key) }
