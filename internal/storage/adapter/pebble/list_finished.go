package pebble

import (
	"bytes"
	"encoding/base64"
	"slices"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxDoneScan bounds the index entries that one page of finished tasks looks
// at in a store. The index has the tasks of every status in one order, so a
// listing of the few that failed passes over the many that completed. A page
// that reaches the bound ends early, with a cursor to go on from.
const maxDoneScan = 10_000

// listFinished returns a page of the tasks of a queue that ended with status and
// carry every entry of metadata, the ones that ended last first. Tasks that
// ended in the same second come in the order of their IDs, backwards. The cursor
// is the last entry the page before looked at. A page with a filter also ends
// when it has used up its reads.
func (r *TaskRepository) listFinished(cmd domain.Command, tenantID string, status domain.TaskStatus, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
	if err := r.db.finishedIndexAvailable(); err != nil {
		return nil, err
	}
	l := &listing{page: &domain.TaskPage{Tasks: []*domain.Task{}}, limit: limit, entries: r.db.entriesOf(cmd, tenantID, queuekey.Finished), metadata: metadata, reads: reads}
	lower, upper := l.entries.bounds()
	_, before, err := resumePoint([]keyRange{{lower, upper}}, cursor)
	if err != nil {
		return nil, err
	}
	if before != nil {
		upper = before
	}
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()

	last, err := r.scanFinished(it, l, status)
	if err != nil {
		return nil, err
	}
	if last != nil {
		l.page.NextCursor = base64.RawURLEncoding.EncodeToString(last)
	}
	return l.page, nil
}

// scanFinished adds to l the tasks of it that ended with status, from the last
// entry backwards, until the page ends. It returns the last entry it looked at
// when the queue has more behind it, and nil otherwise.
func (r *TaskRepository) scanFinished(it *pebbledb.Iterator, l *listing, status domain.TaskStatus) ([]byte, error) {
	var last []byte
	looked := 0
	for valid := it.Last(); valid; valid = it.Prev() {
		entry, own := l.entries.find(it.Key())
		if !own {
			// The name of an old command can look like a time. An entry of
			// another queue is not read and is never a cursor.
			continue
		}
		if l.endsAt(last) || looked >= r.doneScan {
			return last, nil
		}
		looked++
		last = append(last[:0], it.Key()...)
		if string(it.Value()) != string(status) {
			continue // the value says so without a look at the task
		}
		task, err := r.finishedTask(entry, last, status)
		if err != nil {
			return nil, err
		}
		l.add(task)
	}
	return nil, it.Error()
}

// finishedTask loads the task that entry, the finished one with the given key,
// points at. It returns nil when the task is gone and when the key is not its
// own.
func (r *TaskRepository) finishedTask(entry queuekey.Entry, key []byte, status domain.TaskStatus) (*domain.Task, error) {
	task, err := r.indexedTask(string(entry.ID), status)
	if err != nil || task == nil || task.FinishedAt == nil || !bytes.Equal(doneKey(task), key) {
		return nil, err
	}
	return task, nil
}

// listFinished merges the finished tasks of the shards into one listing, so
// the ones that ended last come first whichever shard they are in. An entry has
// the same key in every shard, so one key says how far all of them were read.
//
// Each shard starts at the cursor, so the page gets as far as the shard that was
// read least. A filter therefore has the same share of its reads in each.
func (s *ShardedTaskRepository) listFinished(cmd domain.Command, tenantID string, status domain.TaskStatus, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
	share := max(1, *reads/len(s.shards))
	var tasks []*domain.Task
	// Every shard was read down to this entry, and nothing is known about
	// what comes after it. It is empty once all of them were read to the end.
	readTo := ""
	for _, shard := range s.shards {
		left := share
		page, err := shard.listFinished(cmd, tenantID, status, metadata, limit, cursor, &left)
		if err != nil {
			return nil, err
		}
		*reads -= share - left
		tasks = append(tasks, page.Tasks...)
		readTo = max(readTo, cursorKey(page.NextCursor))
	}
	slices.SortFunc(tasks, func(a, b *domain.Task) int { return bytes.Compare(doneKey(b), doneKey(a)) })
	sure := 0
	for sure < len(tasks) && string(doneKey(tasks[sure])) >= readTo {
		sure++
	}
	next := readTo
	if sure > limit {
		sure = limit
		next = string(doneKey(tasks[limit-1]))
	}
	page := &domain.TaskPage{Tasks: append([]*domain.Task{}, tasks[:sure]...)}
	if next != "" {
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(next))
	}
	return page, nil
}

// cursorKey decodes a cursor that a store has made.
func cursorKey(cursor string) string {
	key, _ := base64.RawURLEncoding.DecodeString(cursor)
	return string(key)
}
