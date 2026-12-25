package statestream

import (
	"errors"
	"fmt"
	"io"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// Entries is what Load reads from. Next behaves as that of a Reader.
type Entries interface {
	Next() (key, value []byte, err error)
}

// Load writes the entries that are left to the store of w, in batches. It
// leaves out those that keep refuses; a nil keep takes all.
func Load(entries Entries, w *walsync.Writer, keep func(key []byte) bool) error {
	b := batches{writer: w, batch: w.DB().NewBatch()}
	defer func() { _ = b.batch.Close() }()
	for {
		key, value, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return b.commit()
		}
		if err != nil {
			return err
		}
		if keep != nil && !keep(key) {
			continue
		}
		if err := b.set(key, value); err != nil {
			return err
		}
	}
}

// A batch ends at so many entries or bytes, whichever comes first. The bytes
// keep it well below half a memtable: Pebble puts a larger one into a table of
// its own.
const (
	batchEntries = 1024
	batchBytes   = 1 << 20
)

// batches writes entries to a store, many in one commit.
type batches struct {
	writer *walsync.Writer
	batch  *pebbledb.Batch
}

func (b *batches) set(key, value []byte) error {
	if err := b.batch.Set(key, value, nil); err != nil {
		return fmt.Errorf("write the state: %w", err)
	}
	if b.batch.Count() < batchEntries && b.batch.Len() < batchBytes {
		return nil
	}
	return b.commit()
}

func (b *batches) commit() error {
	if b.batch.Empty() {
		return nil
	}
	if err := b.writer.Commit(b.batch); err != nil {
		return fmt.Errorf("write the state: %w", err)
	}
	b.batch.Reset()
	return nil
}
