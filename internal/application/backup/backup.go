package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Backup is a captured cluster. Whoever began it closes it.
type Backup struct {
	service  *Service
	manifest archive.Manifest
	views    []View // nil where the state has been sent
	began    time.Time
	closed   bool
}

// errNoRecord refuses the backup of a cluster that has no ID yet, which the
// archive has to name.
var errNoRecord = domain.ErrFeatureUnavailable.Withf("the cluster has no ID yet; it gets one as soon as every node of it runs a release that knows cluster versions, see GET /version")

// capture takes the view of every shard, the first shard first.
func (b *Backup) capture(ctx context.Context) error {
	opts := b.service.opts
	if err := b.service.requireLeadership(); err != nil {
		return err
	}
	b.manifest = archive.Manifest{CreatedBy: opts.CreatedBy, DataFormatVersion: opts.DataFormat}
	for i, shard := range opts.Shards {
		// Before the capture, so the archive has what was acknowledged until
		// then.
		described := archive.Shard{Index: i, CapturedAt: opts.Now().UTC()}
		view, err := shard.Capture(ctx)
		if err != nil {
			return fmt.Errorf("capture shard %d: %w", i, err)
		}
		b.views = append(b.views, view)
		described.AppliedIndex, described.Term = view.Position()
		b.manifest.Shards = append(b.manifest.Shards, described)
	}
	record, err := b.views[0].Cluster()
	if err != nil {
		return fmt.Errorf("read the cluster record: %w", err)
	}
	if record.ID == "" {
		return errNoRecord
	}
	b.manifest.ClusterID, b.manifest.ClusterVersion = record.ID, record.Version
	return nil
}

// Manifest describes what was captured. The lengths and the checksums are not
// known before the backup has been sent.
func (b *Backup) Manifest() archive.Manifest { return b.manifest }

// Send writes the archive to w. After an error w has an archive without its
// end, which nobody takes for a whole one. The audit entry of ctx learns how much
// was sent, and whether that was all.
func (b *Backup) Send(ctx context.Context, w io.Writer) error {
	log := b.service.opts.Logger.With("clusterId", b.manifest.ClusterID)
	out := &checkedWriter{w: w, check: func() error {
		if err := b.service.interrupted(); err != nil {
			return err
		}
		return ctx.Err()
	}}
	sent, err := archive.Write(out, b.manifest, b.sendShard)
	took := b.service.opts.Now().Sub(b.began)
	entry := audit.FromContext(ctx)
	entry.Count(audit.DetailBytes, int(out.written))
	entry.Count(audit.DetailShards, len(slices.DeleteFunc(sent.Shards, func(s archive.Shard) bool { return s.SHA256 == "" })))
	if err != nil {
		entry.Interrupted()
		log.Warn("backup ended early", "event", "codeq_backup_failed", "err", err, "sentBytes", out.written, "durationMs", took.Milliseconds())
		return err
	}
	log.Info("backup sent", "event", "codeq_backup_sent", "sentBytes", out.written, "stateBytes", sent.Bytes(), "durationMs", took.Milliseconds())
	return nil
}

// sendShard writes the state of one shard and lets go of it, so what was there
// at the capture does not stay on the disk while the other shards are sent.
func (b *Backup) sendShard(shard int, w io.Writer) error {
	view := b.views[shard]
	b.views[shard] = nil
	return errors.Join(view.Write(w), view.Close())
}

// Close lets go of what was not sent. Another backup can begin then.
func (b *Backup) Close() {
	if b.closed {
		return
	}
	b.closed = true
	for shard, view := range b.views {
		if view == nil {
			continue
		}
		if err := view.Close(); err != nil {
			b.service.opts.Logger.Warn("could not close the view of a shard after a backup", "shard", shard, "err", err)
		}
	}
	b.service.leave()
}

// pieceSize is how much of an archive is sent between two looks at whether the
// backup may go on.
const pieceSize = 64 << 10

// checkedWriter asks check before every piece.
type checkedWriter struct {
	w       io.Writer
	check   func() error
	written int64
}

func (c *checkedWriter) Write(p []byte) (int, error) {
	sent := 0
	for sent < len(p) {
		if err := c.check(); err != nil {
			return sent, err
		}
		n, err := c.w.Write(p[sent:min(len(p), sent+pieceSize)])
		sent += n
		c.written += int64(n)
		if err != nil {
			// The end of the backup also fails a write that waits for the client, and
			// is what the log should name then.
			return sent, errors.Join(c.check(), err)
		}
	}
	return sent, nil
}
