package raft

import (
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"
)

// contacts remembers, while this node leads, when each member last answered it
// and how much of the log that member had. A decision about the members of the
// group needs to know who is there; hashicorp/raft knows and does not tell.
type contacts struct {
	mu sync.Mutex
	// term is the leadership that the rest belongs to, and began is when this
	// node first sent something in it.
	term  uint64
	began time.Time
	peers map[hraft.ServerID]contact
}

// contact is the last answer of one member.
type contact struct {
	at      time.Time
	lastLog uint64
}

// sending runs before a request of a leadership leaves.
func (c *contacts) sending(term uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term > c.term {
		c.term, c.began, c.peers = term, time.Now(), map[hraft.ServerID]contact{}
	}
}

// answered runs when a member has answered a request of a leadership. An
// answer that belongs to an earlier one is too old to say anything.
func (c *contacts) answered(term uint64, member hraft.ServerID, lastLog uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if term == c.term {
		c.peers[member] = contact{at: time.Now(), lastLog: lastLog}
	}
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
// that refuses the entries is one too: the member is there.
func (t contactTransport) AppendEntries(id hraft.ServerID, target hraft.ServerAddress, args *hraft.AppendEntriesRequest, resp *hraft.AppendEntriesResponse) error {
	t.contacts.sending(args.Term)
	if err := t.networkTransport.AppendEntries(id, target, args, resp); err != nil {
		return err
	}
	t.contacts.answered(args.Term, id, resp.LastLog)
	return nil
}
