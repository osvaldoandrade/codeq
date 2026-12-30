// Package queuekey reads the keys of the queue index, which has one key per
// queued task and one per finished task:
//
//	codeq/q/<command>/<tenant>/pending/<priority>/<sequence>/<id>
//	codeq/q/<command>/<tenant>/delayed/<score>/<id>
//	codeq/q/<command>/<tenant>/inprog/<id>
//	codeq/q/<command>/<tenant>/dlq/<id>
//	codeq/q/<command>/<tenant>/done/<time>/<id>
//
// The priority is one byte, the sequence, the score and the time are eight, all
// of them raw. The storage adapter writes the keys (KeyPending and its
// neighbors). Whoever takes one apart does it here.
//
// The names in a key can look like its structure: a command and a tenant may
// be called "pending". Neither of them holds a slash, and a task ID holds none.
// The raw bytes can hold any, so a key is read from its end: the ID, before it
// bytes of a fixed number, before those the state.
//
// Those bytes can still spell the name of a state. The entry of a delayed task
// whose score ends in the bytes "/dlq" ends like a dead letter. Of the places
// at which a key has a state, only one leaves a command without a slash in
// front of it, and that is how the key is read.
package queuekey

import (
	"bytes"
	"encoding/binary"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The fixed parts of a key.
const (
	// Prefix starts every key of the index.
	Prefix = "codeq/q/"

	// Pending, Delayed, Inprog and DLQ stand behind the tenant, one for each
	// state of a queued task, and Done for a finished one.
	Pending = "/pending/"
	Delayed = "/delayed/"
	Inprog  = "/inprog/"
	DLQ     = "/dlq/"
	Done    = "/done/"

	// NoTenant stands for the tenant of a task that has none.
	NoTenant = "_"

	// TimeEnd is past every score and every time in a key: they are seconds
	// since 1970, and no time a client can send is later than the year 9999.
	TimeEnd = 1 << 40

	orderLen = 8
)

// Finished is the state of the key of a finished task. No listing asks for it:
// how the task ended is not in the key but in its value.
const Finished domain.QueueState = "finished"

// Entry is a key of the index, taken apart. Command, Tenant and ID point into
// the key.
type Entry struct {
	Command  []byte // lowercased, as in every queue key
	Tenant   []byte // empty for a task without a tenant
	State    domain.QueueState
	Priority int    // of a ready task
	Order    uint64 // the sequence of a ready task, the score of a delayed one, the time a finished one ended at
	ID       []byte

	prefix []byte // what all keys of this queue and state start with
}

// Read reads a key of the index back to what it was written for. It reports
// false for any other key.
func Read(key []byte) (Entry, bool) {
	if len(key) < len(Prefix) || string(key[:len(Prefix)]) != Prefix {
		return Entry{}, false
	}
	end := bytes.LastIndexByte(key, '/') + 1
	if end == len(key) {
		return Entry{}, false
	}
	head, id := key[len(Prefix):end], key[end:]
	for as := range readings {
		at, ok := readings[as].fits(head)
		if !ok {
			continue
		}
		entry, ok := readings[as].entry(head, at)
		if !ok {
			continue
		}
		entry.ID, entry.prefix = id, key[:len(Prefix)+at+len(readings[as].mark)]
		return entry, true
	}
	return Entry{}, false
}

// Behind returns a key behind the entries of the queue and the state of e, for
// whoever does not want to read them one by one: behind every priority of a
// ready task, every score of a delayed one that is a time, and every time of a
// finished one. For a leased task and a dead letter it returns nil, and the
// caller reads those one by one.
func (e *Entry) Behind() []byte {
	switch e.State {
	case domain.QueueStateReady, domain.QueueStateDelayed:
		return append(bytes.Clone(e.prefix), coretask.MaxPriority+1)
	case Finished:
		return binary.BigEndian.AppendUint64(bytes.Clone(e.prefix), TimeEnd)
	default:
		return nil
	}
}

// reading is a way to read what a key has between the prefix and the task ID:
// "<command>/<tenant><mark><fixed>".
type reading struct {
	state domain.QueueState
	mark  string
	fixed int // bytes
	// late is for a score that is no time a task can be due at.
	late bool
}

// readings are in the order of their likelihood. At most one of them makes an
// entry of a key.
var readings = [...]reading{
	{state: domain.QueueStateReady, mark: Pending, fixed: 1 + 1 + orderLen + 1}, // <priority>/<sequence>/
	{state: domain.QueueStateDelayed, mark: Delayed, fixed: orderLen + 1},       // <score>/
	{state: Finished, mark: Done, fixed: orderLen + 1},                          // <time>/
	{state: domain.QueueStateInProgress, mark: Inprog},
	{state: domain.QueueStateDLQ, mark: DLQ},
	{state: domain.QueueStateDelayed, mark: Delayed, fixed: orderLen + 1, late: true},
}

// fits reports whether head has the mark where r wants it, and where the mark
// starts.
func (r *reading) fits(head []byte) (int, bool) {
	at := len(head) - r.fixed - len(r.mark)
	return at, at > 0 && string(head[at:at+len(r.mark)]) == r.mark
}

// entry reads head, which has the mark of r at at. It is none when what stands
// in front of the mark is no command and a tenant.
func (r *reading) entry(head []byte, at int) (Entry, bool) {
	sep := bytes.LastIndexByte(head[:at], '/')
	if sep < 0 || sep+1 == at || bytes.IndexByte(head[:sep], '/') >= 0 {
		return Entry{}, false
	}
	e := Entry{Command: head[:sep], Tenant: head[sep+1 : at], State: r.state}
	if string(e.Tenant) == NoTenant {
		e.Tenant = nil
	}
	fixed := head[len(head)-r.fixed:]
	switch r.state {
	case domain.QueueStateReady:
		if fixed[0] > coretask.MaxPriority || fixed[1] != '/' {
			return Entry{}, false
		}
		e.Priority, e.Order = int(fixed[0]), binary.BigEndian.Uint64(fixed[2:])
	case domain.QueueStateDelayed, Finished:
		e.Order = binary.BigEndian.Uint64(fixed)
		if (e.Order >= TimeEnd) != r.late {
			return Entry{}, false
		}
	default: // the key of a leased task and of a dead letter has nothing more
	}
	return e, true
}
