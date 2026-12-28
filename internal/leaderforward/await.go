package leaderforward

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// A shard has no leader for some milliseconds while a node hands it to another one, and
// for longer after its leader was lost. A request that needs the leader waits for the next
// one, and is refused when its time is over.
//
// It waits only as long as nothing of it was written, and only on the node that got it
// from the client. A node that gets it from another one refuses it at once, so that the
// time counts once and the first node can look for a better leader. So does a node that
// knows the address of no other one: it passes nothing on, whoever leads next.

const (
	// DefaultLeaderWait is how long a request waits for leaders in all, counted from its
	// arrival. An election with the default timeouts of Raft is over by then as a rule.
	DefaultLeaderWait = 2 * time.Second

	// A request that waits looks for a leader after firstPoll, and then after twice as
	// long each time, up to lastPoll. To look costs a lock and no request.
	firstPoll = 5 * time.Millisecond
	lastPoll  = 50 * time.Millisecond

	// sameLeaderPause is when a leader that has refused a request, or could not be reached,
	// gets it again if nobody else leads until then. It doubles each time.
	sameLeaderPause = 250 * time.Millisecond
)

// await looks until ready returns true. It returns false when the time of the request is
// over, its client has gone, or this node knows nobody to pass it on to.
func (st *requestState) await(ctx context.Context, ready func() bool) bool {
	for pause := firstPoll; ; pause = min(2*pause, lastPoll) {
		left := time.Until(st.waitUntil)
		if left <= 0 {
			return false
		}
		if ready() {
			return true
		}
		if pause == firstPoll && !st.fwd.knowsOthers() {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(pause, left)):
		}
	}
}

// leaderless reports that no node can take a request of this kind now. One that writes a
// single task needs the leader of its group only, and which group that is shows later.
func (v view) leaderless(kind routeKind) bool {
	if v.leads > 0 {
		return false
	}
	if kind == kindSingle {
		return v.known == 0 && v.groups > 0
	}
	return v.known < v.groups
}

// followView sends a request to the node that leads every group. When that one no longer
// takes it, followView waits for a view in which another node does. It returns false if
// this one has to decide again what to do with the request.
func (f *Forwarder) followView(c *gin.Context, kind routeKind, st *requestState, v view, pause time.Duration) (answered bool) {
	refuse := f.forward(c, st, v.target)
	if refuse == nil {
		return true
	}
	again := time.Now().Add(pause)
	if st.await(c.Request.Context(), func() bool {
		now := f.leadership()
		if now.leaderless(kind) || decide(kind, now) == decideUnavailable {
			return false
		}
		return now.target != v.target || !now.unified || time.Now().After(again)
	}) {
		return false
	}
	refuse()
	return true
}

// follow sends a request that this node has not served, because it does not lead the group
// that the request is about, to the node that does. err is what the group has said.
//
// A node that leads all the same has asked the others whether it does, and too few have
// answered (heldAnswer). It knows nobody who could take the request, and to ask again
// would only take longer.
func (f *Forwarder) follow(c *gin.Context, st *requestState, err error) {
	group, target := f.groupOf(err), hintAddr(err)
	if group != nil && !f.allowedTarget(target) && group.RequireWriteLeader() == nil {
		st.release()
		f.refuse(c, resultNoLeader, target, err)
		return
	}
	for pause := sameLeaderPause; ; pause *= 2 {
		refuse := f.forward(c, st, target)
		if refuse == nil {
			return
		}
		next, here, found := f.nextLeader(c.Request.Context(), st, group, target, pause)
		switch {
		case !found:
			refuse()
			return
		case here:
			f.startOver(c, st)
			return
		default:
			target = next
		}
	}
}

// nextLeader waits for a node that a request can go to after target has not taken it: one
// that leads the group now, or target again after a pause. here says that it is this one.
// It has found none when the time of the request is over, without a group, and when this
// node leads and has no HTTP API to serve the request with (ServeHere).
func (f *Forwarder) nextLeader(ctx context.Context, st *requestState, group asked, target string, pause time.Duration) (next string, here, found bool) {
	if group == nil {
		return "", false, false
	}
	again := time.Now().Add(pause)
	found = st.await(ctx, func() bool {
		err := group.RequireWriteLeader()
		next, here = hintAddr(err), err == nil
		return here || f.allowedTarget(next) && (next != target || time.Now().After(again))
	})
	return next, here, found && (!here || f.here != nil)
}

// asked is a group that says who may write to it.
type asked interface{ RequireWriteLeader() error }

// groupOf returns the group whose refusal err is, or nil when that does not show.
func (f *Forwarder) groupOf(err error) asked {
	var group asked
	switch {
	case errors.As(err, &group):
		return group
	case len(f.groups) == 1:
		return f.groups[0]
	default:
		return nil
	}
}

// ServeHere names the HTTP API of this node. It serves a request again that this node
// could not serve before it became the leader. Call it before the first request.
func (f *Forwarder) ServeHere(api http.Handler) {
	if f != nil {
		f.here = api
	}
}

// startOver has the HTTP API of this node serve a request as if another node had passed
// it on. The handler that ran before has written nothing, and cannot run twice.
func (f *Forwarder) startOver(c *gin.Context, st *requestState) {
	start, self := time.Now(), f.peers()[f.selfID]
	req, err := f.newRequest(c.Request.Context(), c, st, "")
	if err != nil {
		f.refuse(c, resultError, self, err)
		return
	}
	req.RemoteAddr, req.RequestURI = c.Request.RemoteAddr, c.Request.RequestURI
	c.Set(relayedKey, true)
	f.here.ServeHTTP(c.Writer, req)
	f.record(c, resultOK, self, c.Writer.Status(), time.Since(start), nil)
}
