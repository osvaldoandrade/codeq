package raft

import (
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"
)

// contacts remembers, while this node leads, when each member last answered it
// and how much of the log that member had. A decision about the members of the
// group needs to know who is there; hashicorp/raft knows and does not tell.
//
// It also numbers the requests of this node, and remembers the last one each
// member accepted. That is how a leader learns that a member took it for the
// leader after a given moment, without a clock: see DB.ConfirmLeadership.
type contacts struct {
	mu sync.Mutex
	// term is the leadership that the rest belongs to, and began is when this
	// node first sent something in it.
	term  uint64
	began time.Time
	peers map[hraft.ServerID]contact
	// sent is the number of the last request that left this node. It goes on
	// from one leadership to the next.
	sent uint64
	// noted is closed when the next answer of this leadership is noted. It is
	// nil while nobody waits for one.
	noted chan struct{}
}

// contact is the last answer of one member.
type contact struct {
	at      time.Time
	lastLog uint64
	// accepted is the number of the last request that the member answered as
	// a follower of this leadership; 0 when it has accepted none.
	accepted uint64
}

// sending runs before a request of a leadership leaves, and returns the number
// of the request.
func (c *contacts) sending(term uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term > c.term {
		c.term, c.began, c.peers = term, time.Now(), map[hraft.ServerID]contact{}
	}
	c.sent++
	return c.sent
}

// answered runs when a member has answered request number of a leadership.
// accepted says that the member took this node for its leader when it
// answered. An answer that belongs to an earlier leadership is too old to say
// anything.
func (c *contacts) answered(term uint64, member hraft.ServerID, lastLog, number uint64, accepted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term != c.term {
		return
	}
	last := c.peers[member]
	last.at, last.lastLog = time.Now(), lastLog
	if accepted {
		// Requests to one member can overtake each other: a heartbeat is a
		// call of its own beside the entries.
		last.accepted = max(last.accepted, number)
	}
	c.peers[member] = last
	if c.noted != nil {
		close(c.noted)
		c.noted = nil
	}
}

// next returns a channel that is closed when the next answer is noted.
// Whoever wants to miss none takes it before it looks at what is noted.
func (c *contacts) next() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.noted == nil {
		c.noted = make(chan struct{})
	}
	return c.noted
}

// now returns the number of the last request that has left. Every request
// that is sent from now on has a higher one.
func (c *contacts) now() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sent
}

// acceptedAfter reports whether a member has accepted, in a leadership, a
// request with a number above after.
func (c *contacts) acceptedAfter(term uint64, member hraft.ServerID, after uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return term == c.term && c.peers[member].accepted > after
}

// in returns the last answer of a member in a leadership, and when that
// leadership began to ask. Both are zero when it has not.
func (c *contacts) in(term uint64, member string) (last contact, began time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term != c.term {
		return contact{}, time.Time{}
	}
	return c.peers[hraft.ServerID(member)], c.began
}

// contactTransport notes the answers of the members in contacts. Every
// heartbeat is a call of AppendEntries of its own, whatever else is on its way
// to the member, so the note is at most two heartbeats old while the member
// answers.
type contactTransport struct {
	networkTransport
	contacts *contacts
}

// AppendEntries sends entries or a heartbeat and notes the answer. An answer
// that refuses the entries is one too: the member is there. A member that
// answers with the term of the request has taken this node for its leader,
// whether the entries fitted its log or not; one that knows a later term
// answers with that.
func (t contactTransport) AppendEntries(id hraft.ServerID, target hraft.ServerAddress, args *hraft.AppendEntriesRequest, resp *hraft.AppendEntriesResponse) error {
	number := t.contacts.sending(args.Term)
	if err := t.networkTransport.AppendEntries(id, target, args, resp); err != nil {
		return err
	}
	t.contacts.answered(args.Term, id, resp.LastLog, number, resp.Term == args.Term)
	return nil
}
