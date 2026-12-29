package audit

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Subject is what is known about an action before it runs.
type Subject struct {
	TenantID  string
	Actor     string
	Action    Action
	Target    string
	RequestID string
}

// Entry collects what one administrative action does while it runs. The route
// opens it and puts it in the context of the request, and the code that decides
// and writes notes the facts that only it knows.
//
// All methods do nothing on a nil Entry, so the same code also serves the calls
// that no administrator made.
type Entry struct {
	now func() time.Time
	// kept says that the trail takes records. A cluster that still runs an
	// older release does not (ADR 0024).
	kept bool

	mu     sync.Mutex
	record Record
	// counted says that the action counts what it changes, and changes is how
	// much that is so far.
	counted   bool
	changes   int
	unchanged bool
	// staged says that a batch has the record, and applied that the commit
	// which is the whole action succeeded.
	staged  bool
	applied bool
	// handedOn says that the record of the action is kept by another node.
	handedOn bool
	// announced says that the trail has the record without its end, and
	// interrupted that the action stopped after its request was answered.
	announced   bool
	interrupted bool
}

// Open starts the entry of an action. kept says whether the trail takes
// records; without it the entry is only for the log.
func Open(subject Subject, kept bool, now func() time.Time) *Entry {
	return &Entry{now: now, kept: kept, record: Record{
		ID:        uuid.NewString(),
		TenantID:  subject.TenantID,
		Actor:     bounded(subject.Actor, maxNameLength),
		Action:    subject.Action,
		Target:    bounded(subject.Target, maxNameLength),
		RequestID: bounded(subject.RequestID, maxRequestIDLength),
	}}
}

// contextKey is the context key of the entry.
type contextKey struct{}

// NewContext returns ctx with entry in it.
func NewContext(ctx context.Context, entry *Entry) context.Context {
	return context.WithValue(ctx, contextKey{}, entry)
}

// FromContext returns the entry of the administrative action that ctx belongs
// to, or nil when it belongs to none.
func FromContext(ctx context.Context) *Entry {
	entry, _ := ctx.Value(contextKey{}).(*Entry)
	return entry
}

// Target notes what the action is for, when the path of its route does not say
// it.
func (e *Entry) Target(name string) {
	e.note(func() { e.record.Target = bounded(name, maxNameLength) })
}

// HandedOn notes that another node has brought the action to its end and keeps
// the record of all of it, also of what this node has done.
func (e *Entry) HandedOn() {
	e.note(func() { e.handedOn = true })
}

// Unchanged notes that the target already was as the action wants it. Such an
// action leaves no record. Administrative writes are idempotent so that a
// controller can repeat them, and one that does would fill the trail.
func (e *Entry) Unchanged() {
	e.note(func() { e.unchanged = true })
}

// Versions notes the version of the target before and after the action. 0
// stands for a target that does not exist. When they are the same the target
// is unchanged.
func (e *Entry) Versions(before, after int64) {
	e.note(func() {
		e.record.VersionBefore, e.record.VersionAfter = before, after
		e.unchanged = before == after
	})
}

// Count adds n to the things that the action changed, under name. An action
// that counts is done in several commits and calls it after each one, so the
// record says how far a call that failed had come. An action that counted
// nothing changed nothing.
func (e *Entry) Count(name string, n int) {
	e.note(func() {
		e.counted = true
		e.changes += n
		sum, _ := e.record.Detail[name].(int)
		e.detail(name, sum+n)
	})
}

// Flag notes a fact that is true or false.
func (e *Entry) Flag(name string, value bool) {
	e.note(func() { e.detail(name, value) })
}

// Text notes a short text, such as a command or the reason a client gave. It is
// bounded here, and an empty one is not noted. Never pass a payload, a result, a
// token or a webhook.
func (e *Entry) Text(name, value string) {
	if value != "" {
		e.note(func() { e.detail(name, bounded(value, maxTextLength)) })
	}
}

func (e *Entry) note(fact func()) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	fact()
}

func (e *Entry) detail(name string, value any) {
	if e.record.Detail == nil {
		e.record.Detail = map[string]any{}
	}
	e.record.Detail[name] = value
}

// Stage gives write the record of an action that is one commit, to be put in
// the batch of that commit. The trail then holds the record if and only if the
// action took effect, whatever the client gets to know about it. write is not
// called when there is no record to keep, or when a batch already has it. Nor is
// it when the action has counted what earlier commits of it changed: the trail has
// to tell about those also when this one fails.
//
// A record that write cannot put in the batch does not stop the action. It is
// written after it, like that of an action that takes several commits.
func (e *Entry) Stage(write func(Record) error) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.kept || e.unchanged || e.staged || e.changes > 0 {
		return
	}
	e.record.Outcome = Succeeded
	e.stamp()
	e.staged = write(e.record) == nil
}

// Applied notes that the commit which is the whole action succeeded. The action
// is done from then on, also when its request still fails: the client can leave
// while the server waits for something else.
func (e *Entry) Applied() {
	e.note(func() { e.applied = true })
}

// Announce has write store the record before the action takes effect, for an
// action that nobody can take back, like handing out a copy of everything. The
// outcome is unknown until the entry is closed: its record then replaces this
// one, which has the same ID and the same time. When Announce fails, the action
// must not go on.
func (e *Entry) Announce(write func(Record) error) error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.kept {
		return nil
	}
	e.record.Outcome = Unknown
	e.stamp()
	if err := write(e.record); err != nil {
		return err
	}
	e.announced = true
	return nil
}

// Interrupted notes that the action stopped on the way although its request was
// answered with a success: the answer is a stream, and it had begun.
func (e *Entry) Interrupted() {
	e.note(func() { e.interrupted = true })
}

// stamp sets the time of the record once. A store calls Stage with its lock
// held, so the records of one store have the order of its commits.
func (e *Entry) stamp() {
	if e.record.At.IsZero() {
		e.record.At = e.now().UTC()
	}
}
