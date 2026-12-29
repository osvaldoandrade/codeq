// Package remote is what the Go clients have in common: which node they talk to,
// where their token comes from, how long they wait between two tries, how a request
// goes over HTTP, and what can be done about one that failed.
package remote

import (
	"math/rand/v2"
	"strings"
	"sync"
)

// Addresses are the nodes that a client can talk to. The client uses one of them at
// a time, and all of its requests use the same one: it goes on to the next when that
// one does not answer.
type Addresses struct {
	mu    sync.Mutex
	nodes []string
	at    int
	// leader is a node that another one has named as the leader. It is used in
	// place of nodes[at] until it does not answer.
	leader string
}

// NewAddresses returns the nodes, of which there has to be one. The client begins
// with any of them, so that many clients do not all begin with the first.
func NewAddresses(nodes []string) *Addresses {
	draw := rand.IntN
	return &Addresses{nodes: nodes, at: draw(len(nodes))}
}

// SplitAddresses returns the nodes of a setting that separates them by commas.
func SplitAddresses(setting string) []string {
	var nodes []string
	for node := range strings.SplitSeq(setting, ",") {
		if node = strings.TrimSpace(node); node != "" {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// Len returns how many nodes there are, without a leader that is not one of them.
func (a *Addresses) Len() int { return len(a.nodes) }

// Current returns the node to talk to.
func (a *Addresses) Current() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current()
}

func (a *Addresses) current() string {
	if a.leader != "" {
		return a.leader
	}
	return a.nodes[a.at]
}

// Leave goes on to the next node. It does nothing when node is no longer the current
// one, because another request has left it already.
func (a *Addresses) Leave(node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if node != a.current() {
		return
	}
	// The node that named a leader is not the leader itself, so the next one is
	// the one after it in both cases.
	a.leader = ""
	a.at = (a.at + 1) % len(a.nodes)
}

// Follow makes leader the current node, which the node from has named.
func (a *Addresses) Follow(from, leader string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if from == a.current() && leader != "" {
		a.leader = leader
	}
}
