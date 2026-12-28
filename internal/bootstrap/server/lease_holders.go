package server

import (
	"sync"
	"time"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

// leaseHoldersAge is how old an answer of leaseHolders is at most. Every stream of a node
// that stops asks once a second, and all of them can do with the same answer.
const leaseHoldersAge = 500 * time.Millisecond

// leaseHolders knows the workers that have a task in progress whose result this node can
// store.
type leaseHolders struct {
	rt *pebbleRuntime

	mu    sync.Mutex
	asOf  time.Time
	known map[pebblestore.LeaseHolder]struct{}
}

func (h *leaseHolders) has(workerID, tenantID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now := time.Now(); now.Sub(h.asOf) > leaseHoldersAge {
		h.asOf, h.known = now, make(map[pebblestore.LeaseHolder]struct{}, len(h.known))
		for _, db := range h.rt.dbs {
			db.AddLeaseHolders(now, h.known)
		}
	}
	_, holds := h.known[pebblestore.LeaseHolder{WorkerID: workerID, TenantID: tenantID}]
	return holds
}
