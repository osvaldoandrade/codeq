package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Message is one message of a client, and what becomes of it.
type Message[Out, In any, K comparable, A any] struct {
	Body *Out
	// Key says which answers are for the message.
	Key K
	// On is the link on which the message went out, the last one if there were several.
	On *Link[Out, In, K, A]
	// Again lets the message go out once more when a link ends without its answer. The
	// server has to bear that it gets it twice.
	Again bool
	// Sound says that the caller has made sure that the body can be encoded: every text in
	// it is UTF-8. Then nobody encodes it only to find that out.
	Sound bool
	// InBatch is for Protocol.Together, to say that the message went out with others.
	InBatch bool
	// Unclear says that a link has ended without the answer, so that the message may
	// have been applied before the one that was answered.
	Unclear bool

	sent bool // on the link that it is on
	gone bool // nobody waits for the answer any more
	// awaited says that somebody waits for the answer, which a message gets once at most:
	// the caller of Call at answered, or the one of Wait for the batch that it is in. has
	// says that got is the answer.
	awaited bool
	has     bool

	number uint64 // the order in which the calls began
	size   int
	at     time.Time // when it went out
	// next is the message with the same key that went out after this one.
	next     *Message[Out, In, K, A]
	answered chan reply[A]
	in       *Batch[Out, In, K, A]
	got      reply[A]
}

type reply[A any] struct {
	answer A
	err    error
}

// Link is one stream to a node, from the answer to its Hello to its end. The lock of its
// Stream guards it.
type Link[Out, In any, K comparable, A any] struct {
	// Node is the address.
	Node string

	of     *Stream[Out, In, K, A]
	conn   *grpc.ClientConn
	stream grpc.BidiStreamingClient[Out, In]
	// cut ends the stream at once.
	cut context.CancelCauseFunc
	// most is how large a message can be for the server, in bytes. 0 is any size.
	most int64

	// queue has the messages that are not sent yet, and more says that there are some,
	// or that the link is closing.
	queue []*Message[Out, In, K, A]
	more  chan struct{}
	// taken is the memory of the queue that the writer has taken last, for the queue after
	// this one, and posted are messages of Post that have gone out, for the next ones.
	// bodies belongs to the writer: it is what it sends, until it takes the queue again.
	taken  []*Message[Out, In, K, A]
	posted []*Message[Out, In, K, A]
	bodies []*Out
	// owed are the messages that were sent and have no answer, by their keys. Those with
	// the same key are a list, the first one first.
	owed map[K]*Message[Out, In, K, A]
	// closing says that the client sends nothing more. The server answers what it has got
	// and ends the stream.
	closing bool
	// undone says that the server has done nothing of what it has not answered.
	undone bool

	// made is when the link was made, and heard when its last answer came. watch runs
	// while answers are owed, or did so not long ago, and then watched is true.
	made    time.Time
	heard   time.Time
	watch   *time.Timer
	watched bool

	// over is closed when the stream has ended, for the reason err.
	over chan struct{}
	err  error
}

// impatience is how many times longer than its silence a node may owe one answer while it
// gives others.
const impatience = 4

// openLink connects to a node and says Hello.
func (s *Stream[Out, In, K, A]) openLink(node, token string) (*Link[Out, In, K, A], error) {
	conn, err := grpc.NewClient(node, s.server.Dial...)
	if err != nil {
		return nil, &Failure{Err: fmt.Errorf("%s: %w", node, err)}
	}
	ctx, cut := context.WithCancelCause(s.life)
	late := time.AfterFunc(s.silence, func() { cut(errSilent) })
	defer late.Stop()
	l := &Link[Out, In, K, A]{
		Node: node, of: s, conn: conn, cut: cut,
		more: make(chan struct{}, 1), owed: map[K]*Message[Out, In, K, A]{}, over: make(chan struct{}),
	}
	if err := l.greet(ctx, token); err != nil {
		if errors.Is(context.Cause(ctx), errSilent) {
			err = &Failure{Err: fmt.Errorf("%s: %w", node, errSilent)}
		}
		cut(nil)
		_ = conn.Close()
		return nil, err
	}
	return l, nil
}

func (l *Link[Out, In, K, A]) greet(ctx context.Context, token string) (err error) {
	if l.stream, err = l.of.protocol.Open(ctx, l.conn); err != nil {
		return l.refusal(err)
	}
	// Send fails with io.EOF when the stream has ended already, and Recv then says why.
	if err := l.stream.Send(l.of.protocol.Hello(token)); err != nil && !errors.Is(err, io.EOF) {
		return l.refusal(err)
	}
	first, err := l.stream.Recv()
	if err != nil {
		return l.refusal(err)
	}
	if l.most, err = l.of.protocol.Greeting(first); err != nil {
		return fmt.Errorf("%s: %w", l.Node, err)
	}
	return nil
}

// refusal is the error of a stream that has ended with err in place of its greeting.
func (l *Link[Out, In, K, A]) refusal(err error) error {
	st, _ := status.FromError(err)
	for _, detail := range st.Details() {
		if why, ok := detail.(Refusal); ok {
			return fmt.Errorf("%s: %w", l.Node, refused(why))
		}
	}
	switch st.Code() {
	case codes.Unauthenticated:
		return domain.ErrUnauthorized.Withf("%s: %s", l.Node, st.Message())
	case codes.PermissionDenied:
		return domain.ErrForbidden.Withf("%s: %s", l.Node, st.Message())
	case codes.Unimplemented:
		return wrongAddr("%s is not the %s stream of a codeQ server of v0.9.0 or later: %s", l.Node, l.of.protocol.Kind, st.Message())
	default:
		return &Failure{Err: l.reason(err)}
	}
}

// reason is the text of err, with which the stream has ended.
func (l *Link[Out, In, K, A]) reason(err error) error {
	switch st, _ := status.FromError(err); {
	case l.stream != nil && errors.Is(context.Cause(l.stream.Context()), errSilent):
		return fmt.Errorf("%s: %w", l.Node, errSilent)
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%s has ended the stream", l.Node)
	default:
		return fmt.Errorf("%s: %s: %s", l.Node, st.Code(), st.Message())
	}
}

// Refusal is the message of that name, which the packages of both streams have.
type Refusal interface {
	GetCode() string
	GetMessage() string
	GetRetryAfter() *durationpb.Duration
}

// refused returns a refusal as the error that the HTTP API has for it.
func refused(why Refusal) error {
	return &domain.Error{Code: why.GetCode(), Message: why.GetMessage(), RetryAfter: why.GetRetryAfter().AsDuration()}
}

// WhyNot returns why the server has not done what a message asked for, from the two
// fields that every answer has, and nil when it has.
func WhyNot[R interface {
	comparable
	Refusal
}](ok bool, why R) error {
	var none R
	switch {
	case why != none:
		return refused(why)
	case ok:
		return nil
	default:
		return domain.ErrInternal.Withf("the server has refused a message and does not say why")
	}
}

// encodings are the buffers of prepare. One over maxEncoding is not kept.
var encodings = sync.Pool{New: func() any { return new([]byte) }}

const maxEncoding = 64 << 10

// prepare makes a message ready to be sent. One that cannot be encoded, such as one with
// a text that is not UTF-8, would end the whole stream, and the next one after that.
func (m *Message[Out, In, K, A]) prepare() error {
	m.awaited = true
	body, ok := any(m.Body).(proto.Message)
	if !ok {
		return nil
	}
	if m.Sound {
		m.size = proto.Size(body)
		return nil
	}
	buffer := encodings.Get().(*[]byte)
	defer encodings.Put(buffer)
	encoded, err := proto.MarshalOptions{}.MarshalAppend((*buffer)[:0], body)
	if err != nil {
		return domain.ErrInvalidRequest.Withf("the message cannot be sent: %v", err)
	}
	m.size = len(encoded)
	if cap(encoded) <= maxEncoding {
		*buffer = encoded
	}
	return nil
}

// Over returns a channel that is closed when the stream has ended.
func (l *Link[Out, In, K, A]) Over() <-chan struct{} { return l.over }

// Post sends a message that has no answer of its own (locked). The body can be one that
// was posted before, if nobody changes it.
func (l *Link[Out, In, K, A]) Post(body *Out) {
	var m *Message[Out, In, K, A]
	if n := len(l.posted); n > 0 {
		m, l.posted[n-1] = l.posted[n-1], nil
		l.posted = l.posted[:n-1]
	} else {
		m = &Message[Out, In, K, A]{}
	}
	m.Body = body
	l.push(m)
}

// push hands a message to the writer (locked).
func (l *Link[Out, In, K, A]) push(m *Message[Out, In, K, A]) {
	if l.most > 0 && int64(m.size) > l.most {
		m.answer(reply[A]{err: domain.ErrPayloadTooLarge.Withf("a message of %d bytes is over the limit of the stream, which is %d", m.size, l.most)})
		return
	}
	m.On, m.sent = l, false
	l.queue = append(l.queue, m)
	l.wake()
}

func (l *Link[Out, In, K, A]) wake() {
	select {
	case l.more <- struct{}{}:
	default:
	}
}

// close closes the client's side of the stream once everything in the queue is sent
// (locked).
func (l *Link[Out, In, K, A]) close() {
	l.closing = true
	l.wake()
}

// write sends the messages of the queue until the link closes or ends.
func (l *Link[Out, In, K, A]) write() {
	for {
		select {
		case <-l.more:
		case <-l.over:
			return
		}
		// Whoever is about to send something does so first, and it goes out with the
		// rest: the results of the places that the same answer has set free, for one.
		runtime.Gosched()
		bodies, last := l.take()
		for _, body := range bodies {
			if l.stream.Send(body) != nil {
				return // Recv says why
			}
		}
		clear(bodies)
		if last {
			_ = l.stream.CloseSend()
			return
		}
	}
}

// take returns what goes out next, and whether nothing comes after it. The writer has
// sent what it took before.
func (l *Link[Out, In, K, A]) take() (bodies []*Out, last bool) {
	l.of.Lock()
	defer l.of.Unlock()
	now := time.Now()
	messages := l.queue[:0]
	for _, m := range l.queue {
		if m.gone {
			continue
		}
		messages = append(messages, m)
		m.at, m.sent = now, true
		if m.awaited {
			l.owe(m)
		}
	}
	clear(l.queue[len(messages):])
	l.queue, l.taken = l.taken[:0], messages
	bodies = l.bodies[:0]
	if together := l.of.protocol.Together; together != nil {
		bodies = together(messages, bodies)
	} else {
		for _, m := range messages {
			bodies = append(bodies, m.Body)
		}
	}
	for i, m := range messages {
		if !m.awaited { // nobody knows a message of Post any more
			*m = Message[Out, In, K, A]{}
			l.posted = append(l.posted, m)
		}
		messages[i] = nil
	}
	l.bodies = bodies
	return bodies, l.closing
}

// owe notes that the server owes an answer to m (locked).
func (l *Link[Out, In, K, A]) owe(m *Message[Out, In, K, A]) {
	last := l.owed[m.Key]
	if last == nil {
		l.owed[m.Key] = m
	} else {
		for last.next != nil {
			last = last.next
		}
		last.next = m
	}
	if !l.watched {
		l.watched = true
		l.watch = time.AfterFunc(l.of.silence, l.look)
	}
}

// look cuts a link whose node owes answers for too long. As long as it gives others it is
// only busy, up to a point.
func (l *Link[Out, In, K, A]) look() {
	l.of.Lock()
	defer l.of.Unlock()
	since, owes := l.owesSince()
	if !owes {
		l.watched = false
		return
	}
	most := l.of.silence
	left := impatience*most - time.Since(since)
	if since.Before(l.heard) {
		since = l.heard
	}
	if left = min(left, most-time.Since(since)); left <= 0 {
		l.cut(errSilent)
		return
	}
	l.watch.Reset(left)
}

// owesSince returns when the oldest message went out that has no answer (locked).
func (l *Link[Out, In, K, A]) owesSince() (since time.Time, owes bool) {
	for _, m := range l.owed { // the first one of a list is its oldest
		if !owes || m.at.Before(since) {
			since, owes = m.at, true
		}
	}
	return since, owes
}

// Answered hands an answer to the oldest message with its key. Nobody may wait for it any
// more.
func (l *Link[Out, In, K, A]) Answered(k K, answer A) {
	l.of.Lock()
	defer l.of.Unlock()
	l.Heard(time.Now(), k, answer)
}

// Heard is Answered for a caller that has the lock, and has read the time: an event of the
// server can have many answers (locked).
func (l *Link[Out, In, K, A]) Heard(now time.Time, k K, answer A) {
	l.heard = now
	m := l.owed[k]
	if m == nil {
		return
	}
	if m.next == nil {
		delete(l.owed, k)
	} else {
		l.owed[k] = m.next
	}
	m.answer(reply[A]{answer: answer})
}

// read does what the server says until the stream ends.
func (l *Link[Out, In, K, A]) read() {
	for {
		event, err := l.stream.Recv()
		if err != nil {
			l.err = l.reason(err)
			break
		}
		l.of.protocol.Event(l, event)
	}
	close(l.over)
	l.cut(nil)
	_ = l.conn.Close()
}

// takeUnanswered returns the messages that somebody waits for in vain on a link that has
// ended, in the order of their calls (locked).
func (l *Link[Out, In, K, A]) takeUnanswered() []*Message[Out, In, K, A] {
	if l.watch != nil {
		l.watch.Stop()
	}
	var left []*Message[Out, In, K, A]
	keep := func(m *Message[Out, In, K, A]) {
		if m.awaited && !m.gone {
			left = append(left, m)
		}
	}
	for _, m := range l.owed {
		for m != nil {
			next := m.next
			m.next = nil
			keep(m)
			m = next
		}
	}
	for _, m := range l.queue {
		keep(m)
	}
	l.owed, l.queue = nil, nil
	inOrder(left)
	return left
}
