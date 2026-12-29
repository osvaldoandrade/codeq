package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
)

// backupBegins is how long the server may take until a backup begins to arrive. It captures
// every shard before, and there may be no leader before that. The client gives up a server
// that says nothing sooner.
const backupBegins = 2 * time.Minute

// arrival is where a backup goes while it arrives.
type arrival struct {
	out io.Writer
	// begun stops the clock that runs until the first part is there.
	begun func() bool
	bytes atomic.Int64
	// failed is why out has not taken a part.
	failed error
}

func (a *arrival) Write(p []byte) (int, error) {
	a.begun()
	n, err := a.out.Write(p)
	a.bytes.Add(int64(n))
	a.failed = err
	return n, err
}

// receive writes a backup of the server to out while it arrives. The client checks it on
// the way.
func (c *conn) receive(out io.Writer) error {
	ctx, giveUp := context.WithCancelCause(c.cmd.Context())
	late := time.AfterFunc(backupBegins, func() { giveUp(&overdue{"begun", backupBegins}) })
	in := &arrival{out: out, begun: late.Stop}
	waiting := c.doing
	c.doing = func() string {
		if n := in.bytes.Load(); n > 0 {
			return byteSize(n) + " received"
		}
		return waiting()
	}
	err := c.api.Backup(c.next(ctx, func() {
		late.Stop()
		giveUp(nil)
	}), in)
	c.settled()
	switch interrupted := context.Cause(c.cmd.Context()); {
	case err == nil:
		return nil
	case in.failed != nil:
		return in.failed
	case interrupted != nil:
		return interrupted
	case in.bytes.Load() > 0:
		return c.about(nil, err, byteSize(in.bytes.Load())+" had arrived. If the node has ended the backup, its log says why under codeq_backup_failed.")
	default:
		return c.explain(err)
	}
}

// errNotArrived is what the check of a backup reads in the place of the rest, when that has
// not arrived.
var errNotArrived = errors.New("the backup has not arrived")

// passOn writes a backup to out while it arrives, and checks it on the way as a restore
// would.
func (c *conn) passOn(out io.Writer) (archive.Manifest, error) {
	var (
		m       archive.Manifest
		wrong   error
		checked = make(chan struct{})
	)
	arrived, arriving := io.Pipe()
	go func() {
		defer close(checked)
		if m, wrong = archive.Verify(c.cmd.Context(), arrived); wrong == nil {
			_, wrong = io.Copy(io.Discard, arrived)
		}
		_ = arrived.CloseWithError(wrong) // nobody needs the rest
	}()
	err := c.receive(io.MultiWriter(out, arriving))
	if err != nil {
		_ = arriving.CloseWithError(errNotArrived)
	}
	_ = arriving.Close()
	<-checked
	if wrong != nil && !errors.Is(wrong, errNotArrived) {
		err = wrong
	}
	return m, err
}

// saveBackup takes a backup into the file at path. The file gets its name once
// it was checked, so nobody finds a part of a backup under the name of one.
func (c *conn) saveBackup(path string, force bool) (archive.Manifest, error) {
	if err := mayTakeName(path, force); err != nil {
		return archive.Manifest{}, err
	}
	// CreateTemp opens the file for its owner alone.
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".incomplete-*")
	if err != nil {
		return archive.Manifest{}, err
	}
	m, err := c.receiveFile(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return archive.Manifest{}, errors.Join(err, os.Remove(file.Name()))
	}
	// A long time has passed.
	if err = mayTakeName(path, force); err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return archive.Manifest{}, fmt.Errorf("%w; the backup is whole and stays in %s", err, file.Name())
	}
	syncDir(filepath.Dir(path))
	return m, nil
}

// receiveFile writes a backup to file and checks what the file holds then.
func (c *conn) receiveFile(file *os.File) (archive.Manifest, error) {
	if err := c.receive(file); err != nil {
		return archive.Manifest{}, err
	}
	if err := file.Sync(); err != nil {
		return archive.Manifest{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return archive.Manifest{}, err
	}
	return archive.Verify(c.cmd.Context(), file)
}

// mayTakeName returns nil when a new file can have the name path.
func mayTakeName(path string, force bool) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s exists and is not a regular file", path)
	case !force:
		return fmt.Errorf("%s exists, --force replaces it", path)
	default:
		return nil
	}
}

// syncDir makes a new name in dir last, where the file system can.
func syncDir(dir string) {
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
