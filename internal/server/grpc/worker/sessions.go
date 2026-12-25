package worker

import (
	"sync"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// holder names a worker as a lease does: a worker ID is a label inside a tenant
// (ADR 0018 rule 2).
type holder struct{ tenantID, workerID string }

// Sessions are the open worker streams of this process, by the worker they act
// for. One worker can have several. It exists apart from the Server because the
// scheduler, which the Server needs, tells it of cancel requests. A nil Sessions
// keeps none of them.
type Sessions struct {
	// Busy reports whether a worker has a task in progress whose result this node
	// can store. nil means that nobody knows, and counts as no. Set it before the first
	// session.
	Busy func(workerID, tenantID string) bool

	mu   sync.RWMutex
	open map[holder]map[*streamSession]struct{}
}

// NewSessions returns a registry without a session.
func NewSessions() *Sessions {
	return &Sessions{open: make(map[holder]map[*streamSession]struct{})}
}

// CancelTask tells the worker that holds task that somebody has asked to cancel
// it, on every stream it has open here. It does not wait for any of them. A
// stream whose events back up misses this one, and so does a worker without a
// stream on this node; they learn of the request from their next heartbeat.
func (s *Sessions) CancelTask(task *domain.Task) {
	ev := &workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskCancel{
		TaskCancel: &workerv1.TaskCancel{TaskId: task.ID, Reason: task.CancelReason},
	}}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for sess := range s.open[holder{task.TenantID, task.WorkerID}] {
		sess.offer(ev)
	}
}

func (s *Sessions) busy(sess *streamSession) bool {
	return s != nil && s.Busy != nil && s.Busy(sess.workerID, sess.tenantID)
}

func (s *Sessions) add(sess *streamSession) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	who := holder{sess.tenantID, sess.workerID}
	if s.open[who] == nil {
		s.open[who] = make(map[*streamSession]struct{}, 1)
	}
	s.open[who][sess] = struct{}{}
}

// remove forgets a session. Once it returns nobody offers the session anything
// any more, so its writer can be closed.
func (s *Sessions) remove(sess *streamSession) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	who := holder{sess.tenantID, sess.workerID}
	delete(s.open[who], sess)
	if len(s.open[who]) == 0 {
		delete(s.open, who)
	}
}
