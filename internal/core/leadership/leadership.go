// Package leadership keeps a node from giving an answer that its store only
// seems to justify.
//
// A Raft leader takes itself for the leader until it hears otherwise. One
// whose process got no CPU for a while, in a container that is throttled or
// on a machine that was frozen, still does when it goes on, although the
// others have elected another leader and that one has changed the store
// since. A write of such a node fails when it commits. An
// answer that needs no commit does not fail: the task that a create joined,
// the refusal of a result for a task that looks finished. So an answer to a
// write that ended without a commit leaves a node only after its leadership
// was confirmed, after the request came in: by a commit that began later, or
// by a majority that was asked later (ADR 0028).
//
// A Request collects what that takes for one request. Whoever receives the
// request begins it, the leader gates of the stores note the groups it was
// decided from, and whoever sends the answer confirms it first. A request
// that answers for several items one by one, a batch, gives each item a part
// of its own: what one item read or wrote says nothing about another.
package leadership

import (
	"context"
	"sync"
)

// Mark is a moment in the life of a Raft group on one node.
type Mark struct {
	// Term is the leadership that the node held then.
	Term uint64
	// Number orders the moment among the commits and the confirmations of the
	// group on this node: each of them takes the next number when it begins.
	Number uint64
	// Leads is false when the node did not lead the group then. Nothing
	// confirms such a mark.
	Leads bool
}

// Group is one Raft group as the node that answers a request sees it. A store
// without Raft is a group that needs no confirmation.
type Group interface {
	// LeadershipMark returns the moment of the call.
	LeadershipMark() Mark
	// ConfirmLeadership returns nil once the leadership of since.Term has
	// been confirmed after since: a commit that began later has succeeded, or
	// a majority that was asked later has answered. Otherwise it returns the
	// error of a node that does not lead, and nothing was written.
	ConfirmLeadership(ctx context.Context, since Mark) error
}

// Request is the part that one request plays in the leadership of the groups.
// It is safe for the goroutines that work on the request together.
type Request struct {
	mu      sync.Mutex
	groups  []standing
	inline  [2]standing
	noted   bool
	stored  bool
	refused error
}

// standing is one group of a request.
type standing struct {
	group Group
	// since is when the request came in or, when the node did not lead the
	// group in that term, when a leader gate first let the request pass.
	since Mark
	// noted says that a leader gate of the group let the request pass, so
	// the request may have been decided from the store of the group.
	noted bool
}

type contextKey struct{}

// Begin starts a request that came in now. groups are the groups of the node.
// The context that is returned lets the leader gates find the request.
func Begin(ctx context.Context, groups []Group) (context.Context, *Request) {
	r := &Request{}
	r.groups = r.inline[:0]
	for _, g := range groups {
		r.groups = append(r.groups, standing{group: g, since: g.LeadershipMark()})
	}
	return context.WithValue(ctx, contextKey{}, r), r
}

// Part starts the part that one item plays in the request of ctx, a batch. It
// came in with the batch, so it has the moments of the batch and reads no
// group again; what it notes, stores and is refused is its own. A context
// without a request needs none and comes back as it is, with a nil part.
func Part(ctx context.Context) (context.Context, *Request) {
	whole := From(ctx)
	if whole == nil {
		return ctx, nil
	}
	part := &Request{}
	whole.mu.Lock()
	part.groups = append(part.inline[:0], whole.groups...)
	whole.mu.Unlock()
	for i := range part.groups {
		part.groups[i].noted = false
	}
	return context.WithValue(ctx, contextKey{}, part), part
}

// From returns the request of a context, or nil.
func From(ctx context.Context) *Request {
	r, _ := ctx.Value(contextKey{}).(*Request)
	return r
}

// Note records that a leader gate of g has let the request pass, at the
// moment now. A context without a request belongs to work that answers
// nobody; its gates have nothing to note.
func (r *Request) Note(g Group, now Mark) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.noted = true
	for i := range r.groups {
		s := &r.groups[i]
		if s.group != g {
			continue
		}
		// The moment the request came in stands while the leadership is the
		// same. One that began later was not there to be confirmed then.
		if !s.since.Leads || s.since.Term != now.Term {
			s.since = now
		}
		s.noted = true
		return
	}
	r.groups = append(r.groups, standing{group: g, since: now, noted: true})
}

// Stored records that the request has written what it answers with: a task
// it created, the end of a task. Such an answer says what is in the log of a
// majority, and stands whatever becomes of the leadership afterwards. A store
// calls it after the commit; a nil request needs nothing.
//
// It is for a request with one answer. One operation that decides several
// items at once, some with a commit and some without, tells them apart by
// their outcome instead.
func (r *Request) Stored() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stored = true
	r.mu.Unlock()
}

// Confirm returns nil once the leadership behind the answer of ctx has been
// confirmed since the request came in. A context without a request needs
// nothing. See Request.Confirm.
func Confirm(ctx context.Context) error { return From(ctx).Confirm(ctx) }

// Confirm returns nil once every group the request was decided from has been
// confirmed since the request came in. A request that named no group may
// have read any store, so every group the node led when it came in is
// confirmed. Several groups are asked at the same time.
//
// A request that has stored what it answers with needs nobody: see Stored.
//
// The error is the one of a node that does not lead: nothing was written for
// the answer in question, and the request can go to another node. A request
// that was refused once stays refused.
func (r *Request) Confirm(ctx context.Context) error {
	if r == nil {
		return nil
	}
	var few [2]standing
	ask, err := r.toAsk(few[:0])
	if err != nil || len(ask) == 0 {
		return err
	}
	if len(ask) == 1 {
		err = ask[0].group.ConfirmLeadership(ctx, ask[0].since)
	} else {
		// A copy, so that the usual single group stays on the stack.
		err = confirmAll(ctx, append([]standing(nil), ask...))
	}
	if err == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stored {
		// It wrote while the groups were asked.
		return nil
	}
	if r.refused == nil {
		r.refused = err
	}
	return r.refused
}

// toAsk appends the groups whose leadership the answer of the request needs
// confirmed. There are none when the request has stored its answer, and the
// error is the refusal the request got before.
func (r *Request) toAsk(ask []standing) ([]standing, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stored || r.refused != nil {
		return nil, r.refused
	}
	for _, s := range r.groups {
		if s.since.Leads && (s.noted || !r.noted) {
			ask = append(ask, s)
		}
	}
	return ask, nil
}

// confirmAll asks every group at once and returns the first refusal.
func confirmAll(ctx context.Context, ask []standing) error {
	answers := make(chan error, len(ask))
	for _, s := range ask {
		// goroutine: ends when the group has answered, which the context of
		// the request bounds.
		go func() { answers <- s.group.ConfirmLeadership(ctx, s.since) }()
	}
	var first error
	for range ask {
		if err := <-answers; err != nil && first == nil {
			first = err
		}
	}
	return first
}
