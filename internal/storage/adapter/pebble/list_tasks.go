package pebble

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"

	"github.com/bytedance/sonic"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// keyRange is a [lower, upper) span of one queue index.
type keyRange struct {
	lower, upper []byte
}

func (k keyRange) contains(key []byte) bool {
	return bytes.Compare(key, k.lower) >= 0 && bytes.Compare(key, k.upper) < 0
}

// stateRanges returns the index spans of a (cmd, tenant) queue state in
// listing order. Ready walks the priority buckets from highest to lowest, so
// a listing follows claim order; every other state is one span.
func stateRanges(cmd domain.Command, tenantID string, state domain.QueueState) ([]keyRange, error) {
	var lower, upper []byte
	switch state {
	case domain.QueueStateReady:
		ranges := make([]keyRange, 0, coretask.MaxPriority-coretask.MinPriority+1)
		for p := coretask.MaxPriority; p >= coretask.MinPriority; p-- {
			lo, hi := PrefixPendingPrio(cmd, tenantID, p)
			ranges = append(ranges, keyRange{lo, hi})
		}
		return ranges, nil
	case domain.QueueStateDelayed:
		lower, upper = PrefixDelayed(cmd, tenantID)
	case domain.QueueStateInProgress:
		lower, upper = PrefixInprog(cmd, tenantID)
	case domain.QueueStateDLQ:
		lower, upper = PrefixDLQ(cmd, tenantID)
	default:
		return nil, domain.ErrInvalidQueueState
	}
	return []keyRange{{lower, upper}}, nil
}

// stateStatus is the status a task must have to be listed under state. An
// index entry whose task has another status is stale (a duplicate hint, or a
// transition in flight) and is skipped.
func stateStatus(state domain.QueueState) domain.TaskStatus {
	switch state {
	case domain.QueueStateReady, domain.QueueStateDelayed:
		return domain.StatusPending
	case domain.QueueStateInProgress:
		return domain.StatusInProgress
	case domain.QueueStateDLQ:
		return domain.StatusFailed
	default:
		return ""
	}
}

// maxFilteredReads bounds the entries that one listing with a metadata filter
// reads. No index knows the metadata, so such a listing reads the tasks of the
// state one after the other and keeps those that match. Without a bound, a
// filter that matches nothing would read a whole queue in one request. It is
// ten times the largest page.
const maxFilteredReads = 5000

// listing is one page while it is being read.
type listing struct {
	page  *domain.TaskPage
	limit int
	// entries are the ones of the listed queue state.
	entries queueEntries
	// metadata is what a task must carry to be listed. Empty lists every task.
	metadata map[string]string
	// reads is how many entries a filtered listing may still read. The shards
	// of one listing share it.
	reads *int
}

// endsAt reports whether the page ends at last, the last index key it consumed:
// it is full, or its filter has used up the reads. It never ends before the
// first key, not even when an earlier shard has used them up, so every page
// moves the cursor on.
func (l *listing) endsAt(last []byte) bool {
	return last != nil && (len(l.page.Tasks) >= l.limit || len(l.metadata) > 0 && *l.reads <= 0)
}

// add counts one entry as read and lists its task, if it has one that matches.
func (l *listing) add(task *domain.Task) {
	*l.reads--
	if task != nil && hasMetadata(task, l.metadata) {
		l.page.Tasks = append(l.page.Tasks, task)
	}
}

// hasMetadata reports whether task carries every entry of want.
func hasMetadata(task *domain.Task, want map[string]string) bool {
	for key, value := range want {
		if got, found := task.Metadata[key]; !found || got != value {
			return false
		}
	}
	return true
}

// ListTasks returns up to limit tasks of one (cmd, tenant) queue state that
// carry every entry of metadata, in listing order, resuming after cursor. The
// cursor is the last index key a page consumed; a cursor outside the listed
// queue state fails with domain.ErrInvalidCursor, so it can never reach another
// tenant's keys. A page with a filter ends after maxFilteredReads entries. It
// then has a cursor, and may hold fewer tasks than limit or none.
func (r *TaskRepository) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	reads := maxFilteredReads
	return r.listTasks(cmd, tenantID, state, metadata, limit, cursor, &reads)
}

// listTasks is ListTasks with the reads its filter has left.
func (r *TaskRepository) listTasks(cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
	if status, finished := state.FinishedStatus(); finished {
		return r.listFinished(cmd, tenantID, status, metadata, limit, cursor, reads)
	}
	ranges, err := stateRanges(cmd, tenantID, state)
	if err != nil {
		return nil, err
	}
	start, after, err := resumePoint(ranges, cursor)
	if err != nil {
		return nil, err
	}
	l := &listing{page: &domain.TaskPage{Tasks: []*domain.Task{}}, limit: limit, entries: r.db.entriesOf(cmd, tenantID, state), metadata: metadata, reads: reads}
	for i := start; i < len(ranges); i++ {
		last, more, err := r.scanRange(ranges[i], after, l)
		if err != nil {
			return nil, err
		}
		after = nil
		if !l.endsAt(last) {
			continue // the page goes on in the next span
		}
		if !more {
			if more, err = l.entries.existIn(ranges[i+1:]); err != nil {
				return nil, err
			}
		}
		if more {
			l.page.NextCursor = base64.RawURLEncoding.EncodeToString(last)
		}
		break
	}
	return l.page, nil
}

// resumePoint decodes a cursor into the span it falls in and the key to
// resume after. An empty cursor starts at the first span.
func resumePoint(ranges []keyRange, cursor string) (int, []byte, error) {
	if cursor == "" {
		return 0, nil, nil
	}
	key, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(key) == 0 {
		return 0, nil, domain.ErrInvalidCursor
	}
	for i, rg := range ranges {
		if rg.contains(key) {
			return i, key, nil
		}
	}
	return 0, nil, domain.ErrInvalidCursor
}

// scanRange adds to l the tasks of its entries in rg after the key `after`
// (from the start when nil) until the page ends. It returns the last index key
// it consumed, nil when there was none, and whether rg still holds entries past
// it.
func (r *TaskRepository) scanRange(rg keyRange, after []byte, l *listing) ([]byte, bool, error) {
	it, err := r.db.Iter(rg.lower, rg.upper)
	if err != nil {
		return nil, false, err
	}
	defer it.Close()

	valid := it.First()
	if after != nil {
		valid = it.SeekGE(after)
		if valid && bytes.Equal(it.Key(), after) {
			valid = it.Next()
		}
	}
	want := stateStatus(l.entries.state)
	var last []byte
	for ; valid; valid = it.Next() {
		entry, ok := l.entries.find(it.Key())
		if !ok {
			continue // of another queue: it is not read and is never a cursor
		}
		if l.endsAt(last) {
			return last, true, nil
		}
		last = append(last[:0], it.Key()...)
		task, err := r.indexedTask(string(entry.ID), want)
		if err != nil {
			return nil, false, err
		}
		l.add(task)
	}
	return last, false, it.Error()
}

// indexedTask loads the task an index entry points at. It returns nil without
// error when the body is gone, does not decode, or no longer has the listed
// status: such entries are stale.
func (r *TaskRepository) indexedTask(id string, want domain.TaskStatus) (*domain.Task, error) {
	body, err := r.db.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t domain.Task
	decoded := sonic.Unmarshal(body, &t) == nil
	if !decoded || t.Status != want {
		return nil, nil
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		if errors.Is(err, domain.ErrTaskExpired) {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// existIn reports whether q has an entry in any of the spans.
func (q queueEntries) existIn(ranges []keyRange) (bool, error) {
	for _, rg := range ranges {
		if found, err := q.existBetween(rg.lower, rg.upper); found || err != nil {
			return found, err
		}
	}
	return false, nil
}
