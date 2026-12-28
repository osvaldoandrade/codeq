// Package memberaddr knows the HTTP address of every node of a Raft cluster.
// It is the one place that resolves them: for leader forwarding, for the
// status route and for what the nodes ask each other.
package memberaddr

import (
	"log/slog"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// Directory resolves addresses. raft.peerHTTPAddrs comes first, for the nodes
// that it names. It is what an operator changes when the nodes get other ports or
// TLS, and until somebody has changed the records too, those have the addresses
// from before. The record of a member is for all others: adding a node writes it,
// and every node holds it (ADR 0023). It is safe for concurrent use.
type Directory struct {
	records    func() (map[string]membership.Member, error)
	configured map[string]string
	logger     *slog.Logger
	// unreadable says that the last look at the records failed.
	unreadable atomic.Bool
}

// New returns the directory of a node. configured is raft.peerHTTPAddrs, and
// records returns the member records the node holds, by the ID of the member.
func New(records func() (map[string]membership.Member, error), configured map[string]string, logger *slog.Logger) *Directory {
	return &Directory{records: records, configured: configured, logger: logger}
}

// Of returns the base URL of a node, or "" when nobody has given one.
func (d *Directory) Of(id string) string {
	if addr := d.Configured(id); addr != "" {
		return addr
	}
	return d.read()[id].HTTPAddr
}

// Configured returns the base URL that the settings of this node give another
// one, or "".
func (d *Directory) Configured(id string) string { return d.configured[id] }

// All returns the base URL of every node that has one, by its ID.
func (d *Directory) All() map[string]string {
	all := map[string]string{}
	for id, m := range d.read() {
		all[id] = m.HTTPAddr
	}
	for id, addr := range d.configured {
		if addr != "" {
			all[id] = addr
		}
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
