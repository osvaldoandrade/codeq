package restore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

const (
	// lockName is the file that a restore holds locked, so that a second one does
	// not remove what it writes. It says nothing about the directory.
	lockName = "codeq-restore.lock"
	// lostAndFound is a directory that a file system puts into its root, which is
	// where a volume of its own is mounted.
	lostAndFound = "lost+found"
	// placeholder is a file that the image of the server has in its empty data
	// directory (Dockerfile). Docker copies it into a new volume.
	placeholder = ".keep"
)

// NotEmptyError refuses a directory that holds something.
type NotEmptyError struct {
	Path string
	// Found is what lies in it.
	Found []string
}

func (e *NotEmptyError) Error() string {
	const named = 5
	found := strings.Join(e.Found[:min(len(e.Found), named)], ", ")
	if more := len(e.Found) - named; more > 0 {
		found += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("directory %s is not empty, it has %s: a restore writes to an empty directory only", e.Path, found)
}

// directory is a data directory that a restore writes.
type directory struct {
	path string
	lock io.Closer
}

// begin takes a directory for a restore. It returns a NotEmptyError when it holds
// anything but what an interrupted restore has left, which it removes.
func begin(path string) (*directory, error) {
	if _, err := look(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, err
	}
	// The directory itself may be new. Not every user may look at the one above.
	_ = syncDir(filepath.Dir(path))
	lock, err := vfs.Default.Lock(filepath.Join(path, lockName))
	if err != nil {
		return nil, fmt.Errorf("another restore writes to %s: %w", path, err)
	}
	d := &directory{path: path, lock: lock}
	if err := d.clear(); err != nil {
		d.release()
		return nil, err
	}
	return d, nil
}

// clear looks at the directory again, now that no other restore changes it,
// removes what an interrupted one has left, and marks it as unfinished before
// anything else is written.
func (d *directory) clear() error {
	left, err := look(d.path)
	if err != nil {
		return err
	}
	for _, name := range left {
		if err := os.RemoveAll(filepath.Join(d.path, name)); err != nil {
			return fmt.Errorf("remove what an interrupted restore has left: %w", err)
		}
	}
	if err := os.WriteFile(d.unfinished(), nil, 0o600); err != nil {
		return err
	}
	return syncDir(d.path)
}

// look returns what an interrupted restore has left in the directory at path,
// and a NotEmptyError when something in it is from anybody else. A directory
// that does not exist is empty.
func look(path string) (left []string, err error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	interrupted := false
	for _, entry := range entries {
		switch name := entry.Name(); name {
		case lockName, lostAndFound, placeholder:
		case datadir.UnfinishedRestore:
			interrupted = true
		default:
			left = append(left, name)
		}
	}
	if len(left) > 0 && !interrupted {
		return nil, &NotEmptyError{Path: path, Found: left}
	}
	return left, nil
}

func (d *directory) unfinished() string { return filepath.Join(d.path, datadir.UnfinishedRestore) }

// finish makes the directory one that a server starts with. Every store in it is
// complete, synced and closed.
func (d *directory) finish() error {
	if err := syncDir(d.path); err != nil {
		return err
	}
	if err := os.Remove(d.unfinished()); err != nil {
		return err
	}
	return syncDir(d.path)
}

// release lets another restore have the directory.
func (d *directory) release() {
	_ = os.Remove(filepath.Join(d.path, lockName))
	_ = d.lock.Close()
}

// syncDir makes the names in a directory last.
func syncDir(path string) error {
	dir, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
