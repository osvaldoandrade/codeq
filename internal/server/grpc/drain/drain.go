// Package drain ends the streams of a node that serves them no longer: one that stops,
// and one that was removed from its cluster (ADR 0023).
//
// The server tells each stream once, with the event Drain. From then on it takes and
// answers what the client sends, and begins nothing of its own. The client closes the
// stream when it has the answers it waits for. A client that does not know the event goes
// on waiting, so the server ends its stream when neither side owes the other anything.
package drain

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/safeint"
)

// Notice tells the streams of one gRPC service that they have to end. A nil Notice never
// does.
type Notice struct {
	call atomic.Pointer[Call]
	// open counts the streams, and unfinished those that ended because their time was
	// over.
	open, unfinished atomic.Int64
}

// NewNotice returns a Notice for streams that may stay.
func NewNotice() *Notice {
	n := &Notice{}
	n.call.Store(n.newCall())
	return n
}

func (n *Notice) newCall() *Call { return &Call{notice: n, given: make(chan struct{})} }

// Give calls every stream that is open to end by a time, and every one that opens until
// Renew. Only the first Give counts.
func (n *Notice) Give(by time.Time) {
	if n == nil {
		return
	}
	call := n.call.Load()
	call.once.Do(func() {
		call.by = by
		close(call.given)
	})
}

// Renew lets the streams stay that open from now on, after a Give. Without one it changes
// nothing, because the next Give has to reach the streams that are open.
func (n *Notice) Renew() {
	select {
	case <-n.call.Load().given:
		n.call.Store(n.newCall())
	default:
	}
}

// Streams returns how many streams are open, and how many had something left to say when
// their time was over.
func (n *Notice) Streams() (open, unfinished int64) { return n.open.Load(), n.unfinished.Load() }

// Join adds a stream that opens, and returns what tells it to end. The stream calls leave
// when it has ended.
func (n *Notice) Join() (call *Call, leave func()) {
	if n == nil {
		return &Call{}, func() {}
	}
	n.open.Add(1)
	return n.call.Load(), func() { n.open.Add(-1) }
}

// Call is what tells a stream to end.
type Call struct {
	notice *Notice
	once   sync.Once
	given  chan struct{}
	by     time.Time // set before given is closed
}

// Given is closed when the stream has to end.
func (c *Call) Given() <-chan struct{} { return c.given }

// GraceSeconds is what the event Drain says: how long the stream may last from now on, in
// whole seconds and rounded up. Call it when the stream has to end.
func (c *Call) GraceSeconds() int32 {
	return safeint.Int32(int(math.Ceil(max(time.Until(c.by), 0).Seconds())))
}

// quietTime is how long nothing has come from a client that has nothing left to say.
const quietTime = time.Second

// ErrEnded is the status of a stream that the server has ended. It is the one that a
// client gets when a node dies, so it connects again as it does then.
var ErrEnded = status.Error(codes.Unavailable, "this node serves the stream no longer: open another one, which goes to another node if there is one")

// Await waits for the end of a stream that has been told to end. received gets the error
// that ends the reading of it, when the client has closed the stream or is gone, and Await
// returns that error. It ends the stream itself, and returns an Unavailable, when the time
// is over, or when messages has nothing without an answer, nothing has come for a while,
// and owes says that the client has nothing to report. messages takes nothing after that,
// and all that it has taken has its answer.
func (c *Call) Await(received <-chan error, messages *Gate, owes func() bool) error {
	over := time.NewTimer(time.Until(c.by))
	defer over.Stop()
	look := time.NewTicker(quietTime / 10)
	defer look.Stop()
	seen, since := messages.Entered(), time.Now()
	for {
		select {
		case err := <-received:
			return err
		case <-over.C:
			c.notice.unfinished.Add(1)
			<-messages.Close()
			return ErrEnded
		case <-look.C:
		}
		if entered := messages.Entered(); entered != seen || !messages.Empty() {
			seen, since = entered, time.Now()
			continue
		}
		if time.Since(since) >= quietTime && !owes() && messages.closeEmpty() {
			return ErrEnded
		}
	}
}
