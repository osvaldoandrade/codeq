package pebble

import (
	"bytes"
	"strings"
	"sync"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

// maxCachedTopics bounds the memory of a topicCache. A queue is looked up
// under the command a client sent, topic or not, so nothing else bounds the
// number of names.
const maxCachedTopics = 10_000

// The keys of the topic catalog, for a look at every write of a batch.
var (
	topicKeysStart = []byte(topicKeyPrefix)
	topicKeysEnd   = prefixUpper(topicKeysStart)
)

// topicName names a topic, and with it the queue whose policy the topic is,
// within a tenant. A subscription has the name of its queue here.
type topicName struct{ tenant, name string }

// catalogEntry is what the catalog says about one name: the topic, or that
// there is none, which is missing.
type catalogEntry struct {
	topic   queuetopic.Topic
	missing *queuetopic.NotFoundError
}

// topicCache keeps what the task path has read from the topic catalog, so a
// create or a claim finds the policy of its queue with a map lookup. A queue
// without a topic is remembered as well: that is what most queues are.
//
// An entry stays right until the topic is written, so whoever has written the
// catalog calls forget or reset, after the write and before the writer is
// answered: TopicStore for the writes it makes, DB.NoteApplied for those that
// arrive through the Raft log, on every node. A node that wins an election
// starts with an empty cache on top of that (Open).
//
// The entries are shared by every reader and never change. A nil cache holds
// nothing.
type topicCache struct {
	limit int

	mu      sync.RWMutex
	entries map[topicName]catalogEntry
	// writes counts the calls of forget and reset. An entry that was read
	// before one of them may be older than the write, whichever topic that
	// was, and is not kept.
	writes uint64
}

func newTopicCache() *topicCache {
	return &topicCache{limit: maxCachedTopics, entries: map[topicName]catalogEntry{}}
}

// get returns the entry of a name. A caller that finds none reads the catalog
// and passes writes on to keep.
func (c *topicCache) get(name topicName) (entry catalogEntry, writes uint64, found bool) {
	if c == nil {
		return catalogEntry{}, 0, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, found = c.entries[name]
	return entry, c.writes, found
}

// keep stores an entry read from the catalog after get returned writes. The
// name is copied: the one a caller has can be a piece of a task, which the
// cache would hold in memory with its payload.
func (c *topicCache) keep(name topicName, entry catalogEntry, writes uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writes != writes {
		return
	}
	if len(c.entries) >= c.limit {
		for victim := range c.entries {
			delete(c.entries, victim)
			break
		}
	}
	c.entries[topicName{tenant: strings.Clone(name.tenant), name: strings.Clone(name.name)}] = entry
}

// forget drops the entry of a topic that was written or deleted.
func (c *topicCache) forget(name topicName) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	delete(c.entries, name)
}

// reset drops every entry.
func (c *topicCache) reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	clear(c.entries)
}

// topicCache returns the cache of the topics that this store holds and has
// NoteApplied keep it right from now on.
func (d *DB) topicCache() *topicCache {
	d.topics.CompareAndSwap(nil, newTopicCache())
	return d.topics.Load()
}

// NoteApplied tells the DB that a Raft state machine has written to its store.
// Such a write goes past the methods of the DB on every node, so what the DB
// remembers about the store, the topics, the paused queues and the members of
// the cluster, is corrected here. repr holds the writes in the form of
// pebble.Batch.Repr. It is nil after the whole state was replaced.
func (d *DB) NoteApplied(repr []byte) {
	known := catalogMemory{topics: d.topics.Load(), paused: d.pausedHere(), members: d.members.Load()}
	if known == (catalogMemory{}) {
		return // the catalogs are in another shard
	}
	if repr == nil {
		known.replaced()
		return
	}
	writes, _ := pebbledb.ReadBatch(repr)
	for {
		kind, key, value, ok, err := writes.Next()
		if err != nil {
			// The state machine has applied the same bytes, so this does not
			// happen. If it did, any record might have been written.
			known.replaced()
			return
		}
		if !ok {
			return
		}
		if kind == pebbledb.InternalKeyKindRangeDelete {
			known.rangeDeleted(key, value)
		} else if bytes.HasPrefix(key, catalogKeysStart) {
			known.written(key)
		}
	}
}

// catalogKeysStart is what the keys of all catalogs begin with. Few writes have
// it, and NoteApplied looks at every one.
var catalogKeysStart = []byte(namespace + "admin/")

// catalogMemory is what a DB remembers about the catalogs in its store. Any
// field may be nil.
type catalogMemory struct {
	topics  *topicCache
	paused  *pausedQueues
	members *memberCache
}

// written brings the memory up to date about the record at key.
func (m catalogMemory) written(key []byte) {
	for _, prefix := range [][]byte{topicKeysStart, subscriptionKeysStart} {
		if id, governs := bytes.CutPrefix(key, prefix); governs {
			// The tenant of a topic contains no dot (queuetopic.PhysicalID).
			tenant, name, _ := strings.Cut(string(id), ".")
			m.topics.forget(topicName{tenant: tenant, name: name})
		}
	}
	if ref, isState := refOfStateKey(key); isState {
		m.paused.look(ref)
	}
	if bytes.HasPrefix(key, memberKeysStart) {
		m.members.reset()
	}
}

// rangeDeleted is written for every key from start up to end.
func (m catalogMemory) rangeDeleted(start, end []byte) {
	reaches := func(first, last []byte) bool {
		return bytes.Compare(start, last) < 0 && bytes.Compare(end, first) > 0
	}
	if reaches(topicKeysStart, topicKeysEnd) || reaches(subscriptionKeysStart, subscriptionKeysEnd) {
		m.topics.reset()
	}
	if reaches(queueStateKeysStart, queueStateKeysEnd) {
		m.paused.refresh()
	}
	if bytes.Compare(start, memberKeysEnd) < 0 && bytes.Compare(end, memberKeysStart) > 0 {
		m.members.reset()
	}
}

// replaced is written for every key.
func (m catalogMemory) replaced() {
	m.topics.reset()
	m.paused.refresh()
	m.members.reset()
}
