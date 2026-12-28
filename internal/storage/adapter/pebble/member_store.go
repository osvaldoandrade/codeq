package pebble

import (
	"context"
	"errors"
	"fmt"
	"sync"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// memberKeyPrefix is followed by the ID of a member of the cluster.
const memberKeyPrefix = namespace + "admin/members/"

// The keys of the member records, for a look at every write of a batch.
var (
	memberKeysStart = []byte(memberKeyPrefix)
	memberKeysEnd   = prefixUpper(memberKeysStart)
)

// MemberStore keeps a record of every member of a Raft cluster in its first
// shard (ADR 0023). Raft itself knows the ID and the Raft address of a member;
// the record adds what the nodes need to find each other over HTTP. A cluster
// that was formed by an earlier release has members without one.
type MemberStore struct {
	db    *DB
	cache *memberCache
}

// NewMemberStore returns the store of the records that live in db, the first
// shard.
func NewMemberStore(db *DB) *MemberStore {
	return &MemberStore{db: db, cache: db.memberCache()}
}

// All returns the records this node holds, by the ID of the member. It is
// asked on every request that goes to the leader, so the answer comes from
// memory until a record changes; the caller must not write to it. It may run
// while the DB closes and then fails with ErrClosed.
func (s *MemberStore) All() (map[string]membership.Member, error) {
	members, writes, found := s.cache.get()
	if found {
		return members, nil
	}
	var err error
	if !s.db.runOpen(func() { members, err = s.read() }) {
		return nil, ErrClosed
	}
	if err != nil {
		return nil, err
	}
	s.cache.keep(members, writes)
	return members, nil
}

func (s *MemberStore) read() (members map[string]membership.Member, err error) {
	iter, err := s.db.db.NewIter(&pebbledb.IterOptions{LowerBound: memberKeysStart, UpperBound: memberKeysEnd})
	if err != nil {
		return nil, fmt.Errorf("read the member records: %w", err)
	}
	defer func() { err = errors.Join(err, iter.Close()) }()
	members = map[string]membership.Member{}
	for valid := iter.First(); valid; valid = iter.Next() {
		m, err := membership.DecodeMember(iter.Value())
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", iter.Key(), err)
		}
		members[m.ID] = m
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("read the member records: %w", err)
	}
	return members, nil
}

// Leadership returns the leadership of the first shard that this node holds, once
// its store has what the leaders before it committed. Every leadership has a
// number of its own. On another node the error says who leads.
func (s *MemberStore) Leadership(ctx context.Context) (uint64, error) {
	return s.db.currentLeadership(ctx)
}

// Put stores the record of a member. A record that says the same already is
// not written again. Only the leader of the first shard can, and only once it
// holds what the leaders before it committed.
func (s *MemberStore) Put(ctx context.Context, m membership.Member) error {
	if err := s.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	members, err := s.All()
	if err != nil {
		return err
	}
	if members[m.ID] == m {
		return nil
	}
	err = s.db.Set(memberKey(m.ID), m.Encode())
	s.cache.reset()
	if err != nil {
		return fmt.Errorf("store the record of member %s: %w", m.ID, err)
	}
	return nil
}

// Delete removes the record of a member, if there is one. See Put for who can.
func (s *MemberStore) Delete(ctx context.Context, id string) error {
	if err := s.db.RequireCurrentLeader(ctx); err != nil {
		return err
	}
	members, err := s.All()
	if err != nil {
		return err
	}
	if _, found := members[id]; !found {
		return nil
	}
	err = s.db.Delete(memberKey(id))
	s.cache.reset()
	if err != nil {
		return fmt.Errorf("delete the record of member %s: %w", id, err)
	}
	return nil
}

func memberKey(id string) []byte { return []byte(memberKeyPrefix + id) }

// memberCache keeps the member records in memory, all of them or none. Whoever
// has written one calls reset, after the write and before the writer is
// answered: MemberStore for the writes it makes, DB.NoteApplied for those that
// arrive through the Raft log. A nil cache holds nothing.
type memberCache struct {
	mu      sync.RWMutex
	members map[string]membership.Member // nil when nothing is kept
	// writes counts the calls of reset. Records that were read before one of
	// them may be older than the write and are not kept.
	writes uint64
}

func (c *memberCache) get() (members map[string]membership.Member, writes uint64, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.members, c.writes, c.members != nil
}

func (c *memberCache) keep(members map[string]membership.Member, writes uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writes == writes {
		c.members = members
	}
}

func (c *memberCache) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.members = nil
}

// memberCache returns the cache of the member records in this store and has
// NoteApplied keep it right from now on.
func (d *DB) memberCache() *memberCache {
	d.members.CompareAndSwap(nil, &memberCache{})
	return d.members.Load()
}
