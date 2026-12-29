package leaderforward

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const stateContextKey = "codeq.leaderforward"

// requestState is the per-request forwarding context stored in gin.
type requestState struct {
	fwd      *Forwarder
	body     []byte
	overflow bool
	// waitSeconds is how long a long-poll claim may still wait, counted from
	// arrived. Zero for every other request.
	waitSeconds int
	arrived     time.Time
	// longer is how much more time than usual the leader has for an answer.
	longer time.Duration
	// waitUntil is when the request stops waiting for a leader. It is zero for a
	// request that does not wait.
	waitUntil time.Time
	// claims says that the request asks for tasks.
	claims bool
	// hold says that the answer of this node waits for its leadership to be
	// confirmed. held is that answer while the handlers of the request run, and
	// settled says that what is written from now on needs no check: see heldAnswer.
	hold    bool
	held    *heldAnswer
	settled bool
	// idle is set for a Stream route: how long either side may pause.
	idle time.Duration
	// limit bounds the forward in progress.
	limit *limit
	// publish marks a request that publishes a message to a topic, and messageID is
	// the ID of the message once this node knows it.
	publish   bool
	messageID string
}

// routeKind selects the pre-dispatch leadership rule of a route.
type routeKind int

const (
	// kindSingle routes write one task (or one topic). They forward up front
	// only when one peer leads every group; otherwise they run locally and
	// the not-leader error of the exact group they touched is forwarded.
	kindSingle routeKind = iota
	// kindGated routes (claims and batches) are decided before any item:
	// local when this node leads at least one group, forwarded when one
	// peer leads every group, and 503 otherwise.
	kindGated
)

type decision int

const (
	decideLocal decision = iota
	decideForward
	decideUnavailable
)

// view is a snapshot of this node's write leadership across its groups.
type view struct {
	groups int
	leads  int
	// known counts the groups that another node leads and says so.
	known   int
	target  string
	unified bool
}

// Single gates a single-task or single-topic write route. Like Batch it holds a
// request that comes while there is no leader until there is one (await.go), and
// the answer of this node until its leadership is confirmed (hold.go).
func (f *Forwarder) Single() gin.HandlerFunc { return f.middleware(kindSingle, true, nil) }

// Stream gates a route like Single whose answer can be of any length. The
// leader has the usual time to begin it. From then on it goes on for as long as
// neither the leader nor the client pauses for idle. Neither the request nor its
// answer is held.
func (f *Forwarder) Stream(idle time.Duration) gin.HandlerFunc {
	return f.middleware(kindSingle, false, func(_ *gin.Context, st *requestState) { st.idle = idle })
}

// Longer gates a route like Single, for requests that can take the leader long
// to answer. by returns how much longer than the timeout of the others. These
// routes change the members of the cluster. Their requests are not held, because
// who sends them wants to know at once that there is no leader. Neither are their
// answers: these routes fence what they do with a write of their own, and the node
// that has just handed the leadership over has to say so itself.
func (f *Forwarder) Longer(by func(*gin.Context) time.Duration) gin.HandlerFunc {
	return f.middleware(kindSingle, false, func(c *gin.Context, st *requestState) { st.longer = by(c) })
}

// Read gates a route that reads what only the leader knows, and writes
// nothing. It is not held: this node answers it as well as it can when there is
// no leader, and a leader that reaches no majority has to be able to say who does
// not answer.
func (f *Forwarder) Read() gin.HandlerFunc { return f.middleware(kindSingle, false, nil) }

// Batch gates a batch write route before any item is processed.
func (f *Forwarder) Batch() gin.HandlerFunc { return f.middleware(kindGated, true, nil) }

// Claim gates a claim, which can be a long poll; the forward timeout grows by
// the request's waitSeconds (capped like the scheduler at 30 s). A claim is not
// held: a worker that gets no task asks again. Neither is its answer: a task that it
// returns was leased with a commit.
func (f *Forwarder) Claim() gin.HandlerFunc {
	return f.middleware(kindGated, false, func(_ *gin.Context, st *requestState) {
		st.claims = true
		if !st.overflow {
			st.waitSeconds, st.arrived = claimWaitSeconds(st.body), time.Now()
		}
	})
}

// Publish gates the route that publishes a message to a topic. It is Single, and it
// gives a message without an ID one before the request goes to the leader. When the
// answer of the leader is lost, the publisher needs the ID to repeat the message
// without storing it twice, and this node has to tell it.
func (f *Forwarder) Publish() gin.HandlerFunc {
	return f.middleware(kindSingle, true, func(_ *gin.Context, st *requestState) { st.publish = true })
}

// middleware builds the gate of a route. hold says whether a request waits for a
// leader, and the answer of this node for its leadership to be confirmed. note, if
// any, keeps what the forwarder has to know of such a request.
func (f *Forwarder) middleware(kind routeKind, hold bool, note func(*gin.Context, *requestState)) gin.HandlerFunc {
	if f == nil {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		st := &requestState{fwd: f, hold: hold}
		if hold && c.GetHeader(HeaderForwarded) == "" {
			st.waitUntil = time.Now().Add(f.leaderWait)
			// The body is read afterwards: many requests can wait at a time.
			st.await(c.Request.Context(), func() bool { return !f.leadership().leaderless(kind) })
		}
		if err := st.bufferBody(c); err != nil {
			apierror.Write(c, apierror.Body(err))
			return
		}
		if note != nil {
			note(c, st)
		}
		c.Set(stateContextKey, st)
		f.dispatch(c, kind, st)
	}
}

// dispatch has the node that leads serve the request. That can be this one.
func (f *Forwarder) dispatch(c *gin.Context, kind routeKind, st *requestState) {
	for pause := sameLeaderPause; ; pause *= 2 {
		v := f.leadership()
		switch decide(kind, v) {
		case decideForward:
			if f.followView(c, kind, st, v, pause) {
				c.Abort()
				return
			}
		case decideUnavailable:
			f.refuse(c, resultNoLeader, v.target, nil)
			return
		case decideLocal:
			if err := f.awaitCurrent(c.Request.Context(), v); err != nil {
				f.notCurrent(c, st, err)
				return
			}
			if st.hold {
				f.serveHeld(c, st)
			} else {
				c.Next()
			}
			return
		}
	}
}

// awaitCurrent holds a write this node is about to serve until its store
// holds what the previous leaders committed. Handlers read before they write,
// to check that the caller owns or may see the task, and a store that is
// behind would refuse the holder of a valid lease.
//
// With one group the answer is final. With several, the group a request
// touches is not known here: the wait covers the groups this node leads, and
// one that cannot catch up does not refuse requests for the others. Storage
// applies the same gate to the exact group before it decides anything.
func (f *Forwarder) awaitCurrent(ctx context.Context, v view) error {
	if v.leads == 0 {
		return nil
	}
	for _, g := range f.groups {
		if err := g.RequireCurrentLeader(ctx); err != nil && len(f.groups) == 1 {
			return err
		}
	}
	return nil
}

// notCurrent answers a write this node cannot serve after all. Nothing was
// read or written: the leadership moved on and the request follows it, or
// this leader could not catch up with its log and the client tries again.
func (f *Forwarder) notCurrent(c *gin.Context, st *requestState, err error) {
	var hint domain.LeaderHint
	if errors.As(err, &hint) {
		f.follow(c, st, err)
		c.Abort()
		return
	}
	f.refuse(c, resultNoLeader, "", err)
}

func decide(kind routeKind, v view) decision {
	switch {
	case v.groups == 0 || v.leads > 0:
		return decideLocal
	case v.unified:
		return decideForward
	case kind == kindSingle:
		return decideLocal
	default:
		return decideUnavailable
	}
}

// leadership calls RequireWriteLeader on every group. The view is unified
// when this node leads no group and every group names the same non-empty
// leader URL. Under RAFT_MUX_ENABLED with one Pebble shard (both
// installations) there is exactly one group, so the view is that group's.
func (f *Forwarder) leadership() view {
	v := view{groups: len(f.groups), unified: true}
	seen := false
	for _, g := range f.groups {
		err := g.RequireWriteLeader()
		if err == nil {
			v.leads++
			continue
		}
		addr := hintAddr(err)
		if addr != "" {
			v.known++
		}
		switch {
		case !seen:
			v.target, seen = addr, true
		case addr != v.target:
			v.unified = false
		}
	}
	if v.leads > 0 || !seen || v.target == "" {
		v.unified = false
	}
	return v
}

func hintAddr(err error) string {
	var hint domain.LeaderHint
	if errors.As(err, &hint) {
		return hint.LeaderHTTPAddr()
	}
	return ""
}

// bufferBody reads the request body once so it can be replayed to the
// leader. Bodies above MaxBodyBytes stay streamable for local handling but
// are marked as not forwardable.
func (st *requestState) bufferBody(c *gin.Context) error {
	body := c.Request.Body
	if body == nil || body == http.NoBody {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(body, MaxBodyBytes+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) > MaxBodyBytes {
		st.overflow = true
		c.Request.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(buf), body), body}
		return nil
	}
	st.body = buf
	c.Request.Body = io.NopCloser(bytes.NewReader(buf))
	return nil
}

func claimWaitSeconds(body []byte) int {
	var req struct {
		WaitSeconds int `json:"waitSeconds"`
	}
	if json.Unmarshal(body, &req) != nil || req.WaitSeconds <= 0 {
		return 0
	}
	return min(req.WaitSeconds, maxClaimWaitSeconds)
}

// spendWait takes the time a long-poll claim has already waited on this node
// off the wait its leader is asked for. A claim whose node loses the
// leadership is forwarded in the middle of its wait, and its caller must not
// wait longer than it asked. A request forwarded on arrival is not changed.
func (st *requestState) spendWait(now time.Time) {
	spent := int(now.Sub(st.arrived) / time.Second)
	if st.waitSeconds == 0 || spent <= 0 {
		return
	}
	st.waitSeconds = max(st.waitSeconds-spent, 0)
	st.body = withField(st.body, "waitSeconds", strconv.Itoa(st.waitSeconds))
}

// nameMessage finds out the ID of the message that the request publishes, and
// writes one into a body without: the one of NameMessage, or else a new one.
func (st *requestState) nameMessage() {
	if !st.publish {
		return
	}
	var named struct {
		MessageID string `json:"messageId"`
	}
	if json.Unmarshal(st.body, &named) != nil {
		return // the leader refuses it
	}
	if named.MessageID != "" {
		st.messageID = named.MessageID
		return
	}
	if st.messageID == "" {
		st.messageID = task.NewID()
	}
	st.body = withField(st.body, messageField, strconv.Quote(st.messageID))
}

// NameMessage is for the handler of a publish, once it has worked on the message
// under an ID. When this node turns out not to lead after all, the message goes to
// the leader under the same ID, and what is stored of it already is not stored again.
func NameMessage(c *gin.Context, id string) {
	if st := stateFrom(c); st != nil {
		st.messageID = id
	}
}

// messageField names the message in the body of a publish and in its answer.
const messageField = "messageId"

// MessageField is the field of an error answer that names the message a publisher
// sent. An answer without it has stored nothing of the message.
func MessageField(id string) gin.H {
	if id == "" {
		return nil
	}
	return gin.H{messageField: id}
}

// withField sets one field of a JSON object and keeps every other one as it was
// sent. value is JSON. A body that is no object stays as it is.
func withField(body []byte, field, value string) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return body
	}
	for name := range fields {
		if strings.EqualFold(name, field) { // as the handlers read it
			delete(fields, name)
		}
	}
	fields[field] = json.RawMessage(value)
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

// WriteError answers a request that failed with err. It is what every handler
// calls: a write refused because this node does not lead goes to the leader,
// see HandleNotLeader, and apierror.Write answers every other error, with the
// fields of extra in the body.
func WriteError(c *gin.Context, err error, extra ...gin.H) {
	if !HandleNotLeader(c, err) {
		apierror.Write(c, err, extra...)
	}
}

// HandleNotLeader forwards the request when err is a Raft not-leader error
// and reports whether it wrote the response. Without a forwarding context (no
// Raft, or the route has no gate) the answer is 503 leader_unavailable, never
// 307.
//
// An error that also carries a write with an unknown outcome is not handled:
// one of the writes of the request may have been applied, so the request must
// not run a second time.
func HandleNotLeader(c *gin.Context, err error) bool {
	var hint domain.LeaderHint
	if errors.Is(err, domain.ErrOutcomeUnknown) || !errors.As(err, &hint) {
		return false
	}
	st := stateFrom(c)
	if st == nil {
		var none *Forwarder
		none.refuse(c, resultDisabled, "", nil)
		return true
	}
	st.fwd.follow(c, st, err)
	c.Abort()
	return true
}

func stateFrom(c *gin.Context) *requestState {
	v, ok := c.Get(stateContextKey)
	if !ok {
		return nil
	}
	st, ok := v.(*requestState)
	if !ok || st == nil || st.fwd == nil {
		return nil
	}
	return st
}
