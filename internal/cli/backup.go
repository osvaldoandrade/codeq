package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/briandowns/spinner"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	backupPath = "/v1/codeq/admin/cluster/backup"

	// backupBegins is how long the server may take to answer. It captures every
	// shard before, and a follower may wait for a leader before that.
	backupBegins = 90 * time.Second
	// backupPauses is how long a backup may stop arriving.
	backupPauses = time.Minute
)

// backupSource asks a server for backups.
type backupSource struct {
	client      *client
	token       string
	begin, idle time.Duration
}

// open asks for a backup and returns it while it arrives.
func (s *backupSource) open(ctx context.Context) (*incoming, error) {
	ctx, giveUp := context.WithCancelCause(ctx)
	limit := time.AfterFunc(s.begin, func() { giveUp(fmt.Errorf("the server has not answered for %v", s.begin)) })
	defer limit.Stop()
	in := &incoming{idle: s.idle, giveUp: giveUp, reason: func() error { return context.Cause(ctx) }}
	resp, err := s.client.stream(ctx, http.MethodPost, backupPath, s.token)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = refusedBackup(resp)
		_ = resp.Body.Close()
	}
	if err != nil {
		defer giveUp(nil)
		if in.reason() != nil {
			return nil, in.reason()
		}
		return nil, err
	}
	in.body = resp.Body
	in.spin = spinner.New(spinner.CharSets[14], 120*time.Millisecond, spinner.WithWriterFile(os.Stderr))
	in.spin.PreUpdate = func(spin *spinner.Spinner) { spin.Suffix = " " + byteSize(in.received.Load()) + " received" }
	in.spin.Start() // it shows nothing where there is no terminal
	return in, nil
}

// incoming is a backup on its way from the server. A read fails when nothing
// arrives for a while.
type incoming struct {
	body     io.ReadCloser
	idle     time.Duration
	received atomic.Int64
	spin     *spinner.Spinner
	// giveUp ends the request, and reason says why it was ended, if it was.
	giveUp context.CancelCauseFunc
	reason func() error
	// failure is why the backup has stopped arriving.
	failure error
}

func (in *incoming) Read(p []byte) (int, error) {
	limit := time.AfterFunc(in.idle, func() { in.giveUp(fmt.Errorf("nothing has arrived for %v", in.idle)) })
	defer limit.Stop()
	n, err := in.body.Read(p)
	in.received.Add(int64(n))
	if err == nil || errors.Is(err, io.EOF) {
		return n, err
	}
	if in.failure = in.reason(); in.failure == nil {
		in.failure = fmt.Errorf("the connection has ended before the backup, after %s; if the node has ended it, its log says why under codeq_backup_failed: %w",
			byteSize(in.received.Load()), err)
	}
	return n, in.failure
}

// Close ends the request, whether the backup has arrived or not.
func (in *incoming) Close() error {
	in.spin.Stop()
	in.giveUp(nil)
	return in.body.Close()
}

// refusedBackup returns the error that the server has answered with.
func refusedBackup(resp *http.Response) error {
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var refused struct {
		domain.Error
		Leaders []struct {
			NodeID string `json:"nodeId"`
		} `json:"leaders"`
	}
	if json.Unmarshal(answer, &refused) != nil || refused.Code == "" {
		// A proxy has answered, or something that is not codeQ.
		return fmt.Errorf("error (%d): %s", resp.StatusCode, answer)
	}
	if refused.Code == domain.ErrLeadershipSplit.Code && len(refused.Leaders) > 0 {
		return fmt.Errorf("%w (codeq cluster transfer %s)", &refused.Error, refused.Leaders[0].NodeID)
	}
	return &refused.Error
}

// saveBackup takes a backup into the file at path. The file gets its name once
// it was checked, so nobody finds a part of a backup under the name of one.
func saveBackup(ctx context.Context, source *backupSource, path string, force bool) (archive.Manifest, error) {
	if err := mayTakeName(path, force); err != nil {
		return archive.Manifest{}, err
	}
	// CreateTemp opens the file for its owner alone.
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".incomplete-*")
	if err != nil {
		return archive.Manifest{}, err
	}
	m, err := receiveBackup(ctx, source, file)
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

// receiveBackup writes a backup to file and checks what the file holds then.
func receiveBackup(ctx context.Context, source *backupSource, file *os.File) (archive.Manifest, error) {
	backup, err := source.open(ctx)
	if err != nil {
		return archive.Manifest{}, err
	}
	_, err = io.Copy(file, backup)
	if err := errors.Join(err, backup.Close()); err != nil {
		return archive.Manifest{}, err
	}
	if err := file.Sync(); err != nil {
		return archive.Manifest{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return archive.Manifest{}, err
	}
	return archive.Verify(&interruptible{ctx: ctx, r: file})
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
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// interruptible is a reader that ends with a context.
type interruptible struct {
	ctx context.Context
	r   io.Reader
}

func (i *interruptible) Read(p []byte) (int, error) {
	if i.ctx.Err() != nil {
		return 0, context.Cause(i.ctx)
	}
	return i.r.Read(p)
}
