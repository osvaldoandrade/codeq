// Package memberaddr knows the HTTP address of every node of a Raft cluster.
// It is the one place that resolves them: for leader forwarding, for the
// status route and for what the nodes ask each other.
package memberaddr

import (
	"log/slog"
	"maps"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// Directory resolves addresses. The record of a member comes first: adding a
// node writes it, and every node holds it (ADR 0023). raft.peerHTTPAddrs comes
// second, for the members that have no record: those of a cluster that was
// formed by an earlier release, or that nobody has changed since. It is safe
// for concurrent use.
type Directory struct {
	records    func() (map[string]membership.Member, error)
	configured map[string]string
	logger     *slog.Logger
	// unreadable says that the last look at the records failed.
	unreadable atomic.Bool
}

// New returns the directory of a node. records returns the member records it
// holds, by the ID of the member, and configured is raft.peerHTTPAddrs.
func New(records func() (map[string]membership.Member, error), configured map[string]string, logger *slog.Logger) *Directory {
	return &Directory{records: records, configured: configured, logger: logger}
}

// Of returns the base URL of a node, or "" when nobody has given one.
func (d *Directory) Of(id string) string {
	if m, found := d.read()[id]; found {
		return m.HTTPAddr
	}
	return d.configured[id]
}

// All returns the base URL of every node that has one, by its ID.
func (d *Directory) All() map[string]string {
	all := maps.Clone(d.configured)
	if all == nil {
		all = map[string]string{}
	}
	for id, m := range d.read() {
		all[id] = m.HTTPAddr
	}
	return all
}

// read returns the member records, and none when they cannot be read: the
// setting still names most nodes then. The log says so once.
func (d *Directory) read() map[string]membership.Member {
	records, err := d.records()
	if err != nil {
		if d.unreadable.CompareAndSwap(false, true) {
			d.logger.Warn("the member records cannot be read; using raft.peerHTTPAddrs alone", "err", err)
		}
		return nil
	}
	d.unreadable.Store(false)
	return records
}
