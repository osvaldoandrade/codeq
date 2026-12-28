package leaderforward

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// heldAnswer is the response writer of a write this node serves itself. It
// lets the answer of the handler out only once the leadership behind it is
// confirmed (leadership.Request). The check comes with the first byte the
// handler sends, so nothing is kept back in memory; an answer that is refused
// is dropped, and the middleware then treats the request as on any node that
// does not lead.
//
// Two kinds of answer pass unchecked. One of 500 and above says that the
// request failed, and nothing about the store. A 429 tells the caller to
// come back later, which it does whatever this node knows.
type heldAnswer struct {
	gin.ResponseWriter
	c       *gin.Context
	st      *requestState
	request *leadership.Request
	// decided says that the handler has begun to answer, and refused why its
	// answer was dropped.
	decided bool
	refused error
	// keys are the headers that were set before the handler ran. A dropped
	// answer takes the ones it added with it.
	keys  []string
	array [8]string
}

// serveHeld runs the handlers of a write behind a held answer, and answers in
// their place when the leadership was not confirmed.
func (f *Forwarder) serveHeld(c *gin.Context, st *requestState) {
	ctx, request := leadership.Begin(c.Request.Context(), f.confirmable)
	c.Request = c.Request.WithContext(ctx)
	held := &heldAnswer{ResponseWriter: c.Writer, c: c, st: st, request: request}
	held.keys = held.array[:0]
	for key := range c.Writer.Header() {
		held.keys = append(held.keys, key)
	}
	st.held = held
	c.Writer = held
	c.Next()
	// A handler that sent no byte has still answered: its status goes out
	// when the chain has ended.
	held.decide()
	c.Writer = held.ResponseWriter
	st.held = nil
	if held.refused != nil {
		held.forget()
		f.notCurrent(c, st, held.refused)
	}
}

// decide runs when the answer begins, and once. It reports whether the
// answer may go out.
func (h *heldAnswer) decide() bool {
	if h.decided {
		return h.refused == nil
	}
	h.decided = true
	if h.st.settled || !apierror.StatusDecidedFromTheStore(h.Status()) {
		return true
	}
	h.refused = h.request.Confirm(h.c.Request.Context())
	return h.refused == nil
}

// forget takes back what a dropped answer has left on the response.
func (h *heldAnswer) forget() {
	header := h.Header()
	for key := range header {
		kept := false
		for _, before := range h.keys {
			kept = kept || before == key
		}
		if !kept {
			delete(header, key)
		}
	}
}

// WriteHeaderNow sends the status and the headers, once the leadership is
// confirmed.
func (h *heldAnswer) WriteHeaderNow() {
	if h.decide() {
		h.ResponseWriter.WriteHeaderNow()
	}
}

// Write sends a piece of the answer, once the leadership is confirmed. The
// piece of an answer that was dropped counts as written, so that the handler
// goes on to its end.
func (h *heldAnswer) Write(body []byte) (int, error) {
	if !h.decide() {
		return len(body), nil
	}
	return h.ResponseWriter.Write(body)
}

// WriteString is Write for a string.
func (h *heldAnswer) WriteString(body string) (int, error) {
	if !h.decide() {
		return len(body), nil
	}
	return h.ResponseWriter.WriteString(body)
}

// Flush sends what was written so far, once the leadership is confirmed.
func (h *heldAnswer) Flush() {
	if h.decide() {
		h.ResponseWriter.Flush()
	}
}

// Unwrap returns the writer behind the held answer, for
// http.ResponseController: a handler that sends something long sets the
// deadline of each write on the connection, which only the writer of the
// server knows. Nothing leaves this way. The controller asks the held answer
// first, and that has the writes and Flush itself.
func (h *heldAnswer) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// release lets what is written from now on pass without a check: the answer
// of the leader that a follower relays, or of this package itself.
func (st *requestState) release() {
	st.settled = true
}

// Item is for the handler of a batch, which answers for every item and not
// for the request. It returns the context to handle one item with, and what
// confirms the outcome of that item: err, unless the item was answered
// without a commit by a node whose leadership is not confirmed. Then the
// outcome is the error of a node that does not lead, and the item was not
// written.
//
// Every item has a part of the request to itself (leadership.Part). An item
// that was written keeps its answer whatever happens to the items beside it,
// and an item that waits for a majority shares the round with them.
//
// A handler that takes every item through Item has done what the held answer
// would do, for each item by itself, and its answer then passes as it is.
func Item(c *gin.Context) (context.Context, func(err error) error) {
	ctx := c.Request.Context()
	st := stateFrom(c)
	if st == nil || st.held == nil {
		return ctx, unconfirmed
	}
	st.settled = true
	ctx, _ = leadership.Part(ctx)
	return ctx, func(err error) error { return apierror.Confirmed(ctx, err) }
}

func unconfirmed(err error) error { return err }

// ConfirmRefusal is for the handler of a batch whose items are decided
// together, in one operation that tells by its outcome what was written: an
// item without an error has a commit behind it, and only a refusal was read
// from the store. It returns err, or the error of a node that does not lead
// when err is such a refusal and the leadership is not confirmed. The
// refusals of the request share one round. Like Item it lets the answer of
// the handler pass as it is.
func ConfirmRefusal(c *gin.Context, err error) error {
	st := stateFrom(c)
	if st == nil || st.held == nil {
		return err
	}
	st.settled = true
	if err == nil {
		return nil
	}
	return apierror.Confirmed(c.Request.Context(), err)
}

// Stored is for the handler of an operation that succeeds only with a
// commit, the result of a task for example. It says that the answer to come
// is about what the request has written, so it leaves without a
// confirmation: it stands whatever becomes of the leadership.
func Stored(c *gin.Context) {
	if st := stateFrom(c); st != nil && st.held != nil {
		st.held.request.Stored()
	}
}
