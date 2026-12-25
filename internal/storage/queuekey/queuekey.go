// Package queuekey reads the keys of the queue index, which has one key per
// queued task:
//
//	codeq/q/<command>/<tenant>/pending/<priority>/<sequence>/<id>
//	codeq/q/<command>/<tenant>/delayed/<score>/<id>
//	codeq/q/<command>/<tenant>/inprog/<id>
//	codeq/q/<command>/<tenant>/dlq/<id>
//
// The priority is one byte, the sequence and the score are eight, all of them
// raw. The storage adapter writes the keys (KeyPending and its neighbors).
// Whoever takes one apart does it here.
//
// The names in a key can look like its structure. A command and a tenant may
// be called "pending", and a command stored before v0.6.0 may hold slashes
// ("jobs/pending"). A key is therefore read from its end, where nothing is
// free-form: a task ID holds no slash, before it lie bytes of a fixed number,
// before those the state, and a tenant holds no slash either.
//
// Those bytes can still spell the name of a state. A dead letter of the old
// command "a/b/delayed" and the tenant "acme" ends in "/delayed/acme/dlq/<id>",
// and "acme/dlq" is eight bytes long, like a score. Such a key fits two
// readings, and the body of the task, which names its command and its tenant,
// tells which one is meant.
package queuekey

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The fixed parts of a key.
const (
	// Prefix starts every key of the index.
	Prefix = "codeq/q/"

	// Pending, Delayed, Inprog and DLQ stand behind the tenant, one for each
	// state of a queued task.
	Pending = "/pending/"
	Delayed = "/delayed/"
	Inprog  = "/inprog/"
	DLQ     = "/dlq/"

	// NoTenant stands for the tenant of a task that has none.
	NoTenant = "_"

	taskPrefix = "codeq/tasks/"
	orderLen   = 8
	// scoreEnd is past every score: a score is a time in seconds since 1970,
	// and no time a client can send is later than the year 9999.
	scoreEnd = 1 << 40
)

// Entry is a key of the index, taken apart. Command, Tenant and ID point into
// the key.
type Entry struct {
	Command  []byte // lowercased, as in every queue key
	Tenant   []byte // empty for a task without a tenant
	State    domain.QueueState
	Priority int    // of a ready task
	Order    uint64 // the sequence of a ready task, the score of a delayed one
	ID       []byte
}

// Read reads a key of the index back to what it was written for. It reports
// false for any other key.
//
// get reads the store the key is from. Read calls it for the body of the task
// when the key fits two readings, which hardly any key does. Without a body
// the entry points at nothing, and Read returns the likelier reading.
func Read(key []byte, get func(key []byte) ([]byte, error)) (Entry, bool) {
	if len(key) < len(Prefix) || string(key[:len(Prefix)]) != Prefix {
		return Entry{}, false
	}
	key = key[len(Prefix):]
	end := bytes.LastIndexByte(key, '/') + 1
	if end == len(key) {
		return Entry{}, false
	}
	head, id := key[:end], key[end:]
	var likelier Entry
	found := false
	for as := range readings {
		at, ok := readings[as].fits(head)
		if !ok {
			continue
		}
		entry, ok := readings[as].entry(head, at)
		if !ok {
			continue
		}
		entry.ID = id
		if found { // there is no key with three readings
			if entry.isOfTask(get) {
				return entry, true
			}
			break
		}
		likelier, found = entry, true
	}
	return likelier, found
}

// isOfTask reports whether the body of the task names the queue of e.
func (e *Entry) isOfTask(get func(key []byte) ([]byte, error)) bool {
	body, err := get([]byte(taskPrefix + string(e.ID)))
	if err != nil {
		return false
	}
	var task domain.Task
	if json.Unmarshal(body, &task) != nil {
		return false
	}
	return string(e.Command) == strings.ToLower(string(task.Command)) && string(e.Tenant) == task.TenantID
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

// readings are in the order of their likelihood, which decides for a key whose
// task is gone.
var readings = [...]reading{
	{state: domain.QueueStateReady, mark: Pending, fixed: 1 + 1 + orderLen + 1}, // <priority>/<sequence>/
	{state: domain.QueueStateDelayed, mark: Delayed, fixed: orderLen + 1},       // <score>/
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

// entry reads head, which has the mark of r at at.
func (r *reading) entry(head []byte, at int) (Entry, bool) {
	sep := bytes.LastIndexByte(head[:at], '/')
	if sep < 0 || sep+1 == at {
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
	case domain.QueueStateDelayed:
		e.Order = binary.BigEndian.Uint64(fixed)
		if (e.Order >= scoreEnd) != r.late {
			return Entry{}, false
		}
	case domain.QueueStateInProgress, domain.QueueStateDLQ:
	}
	return e, true
}
