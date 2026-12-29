package remote

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Protocol is what the streams of workers and those of producers do not have in common.
// Out are the messages of the client and In those of the server. An answer is an A, and
// belongs to the oldest message with its key, a K.
//
// The functions that end with (locked) are called with the lock of the Stream.
type Protocol[Out, In any, K comparable, A any] struct {
	// Kind is worker or producer, for the errors.
	Kind string
	// Open opens a stream.
	Open func(context.Context, *grpc.ClientConn) (grpc.BidiStreamingClient[Out, In], error)
	// Hello returns the first message, which has the token.
	Hello func(token string) *Out
	// Greeting reads the answer to it: the size of the largest message that the server
	// takes, in bytes, or why it does not take the stream. An Elsewhere has the leader.
	Greeting func(*In) (most int64, err error)
	// Event does what the server says on a link.
	Event func(*Link[Out, In, K, A], *In)
	// Final reports whether the error of a try to open a stream is that of the next one
	// too. Then nobody waits for a link any longer.
	Final func(error) bool

	// Together returns what goes out for these messages, appended to into (locked).
	// Without it each one goes out by itself.
	Together func(messages []*Message[Out, In, K, A], into []*Out) []*Out
	// Attached is told of a new link before anything is sent on it, and Ended that a link
	// is over (locked). Refused is told of a Final error (locked). They can be missing.
	Attached func(*Link[Out, In, K, A])
	Ended    func(*Link[Out, In, K, A])
	Refused  func(error)
	// Failed is told why no node takes a stream, before each pause. It can be missing.
	Failed func(error)
}

// Stream is how a client talks to the server over gRPC. It uses one link at a time. It
// makes the first one when there is something to send, and the next one when that link has
// ended or its node gives the client up.
//
// Its lock also guards what the client knows about its links.
type Stream[Out, In any, K comparable, A any] struct {
	sync.Mutex

	protocol Protocol[Out, In, K, A]
	server   *Remote
	// silence is how long a node may take to accept a stream, and how long it may owe
	// answers without giving any.
	silence time.Duration

	// life is the context of every link.
	life context.Context
	end  context.CancelCauseFunc
	// working counts the goroutines.
	working sync.WaitGroup

	// current is the link that takes messages, and nil while there is none.
	current *Link[Out, In, K, A]
	// waiting are the messages that wait for a link, by their numbers.
	waiting    map[uint64]*Message[Out, In, K, A]
	numbered   uint64
	connecting bool
	// failed is why the last try to make a link has failed, and nil once there is one.
	failed error

	// pause and last, the last link, belong to the goroutine that connects.
	pause Backoff
	last  *Link[Out, In, K, A]

	// replies are the channels of calls that have their answer, for the next calls.
	replies sync.Pool
}

// NewStream returns a stream that has not connected yet. It ends with life at the latest.
func NewStream[Out, In any, K comparable, A any](life context.Context, server *Remote, silence time.Duration, p Protocol[Out, In, K, A]) *Stream[Out, In, K, A] {
	s := &Stream[Out, In, K, A]{protocol: p, server: server, silence: silence, waiting: map[uint64]*Message[Out, In, K, A]{}}
	s.life, s.end = context.WithCancelCause(life)
	return s
}

// Close ends the stream and waits for its goroutines. A call that waits returns ErrClosed.
func (s *Stream[Out, In, K, A]) Close() {
	s.end(ErrClosed)
	s.working.Wait()
}

// Go runs f in a goroutine that Close waits for.
func (s *Stream[Out, In, K, A]) Go(f func()) { s.working.Go(f) }

// Life is the context that ends with the stream.
func (s *Stream[Out, In, K, A]) Life() context.Context { return s.life }

// Current returns the link that takes messages, or nil (locked).
func (s *Stream[Out, In, K, A]) Current() *Link[Out, In, K, A] { return s.current }

// Connect makes a link, unless there is one or that is under way (locked).
func (s *Stream[Out, In, K, A]) Connect() {
	if s.current != nil || s.connecting || s.life.Err() != nil {
		return
	}
	s.connecting = true
	s.working.Go(s.connectNow)
}

// connectNow tries until there is a link, or until the error is final.
func (s *Stream[Out, In, K, A]) connectNow() {
	s.breathe()
	var past search
	for s.life.Err() == nil {
		node := s.server.Streams.Current()
		l, err := s.open(node, &past)
		switch {
		case err == nil:
			s.attach(l)
			return
		case s.life.Err() != nil:
			return
		case s.protocol.Final(err):
			s.refuse(err)
			return
		}
		s.Lock()
		s.failed = err
		s.Unlock()
		if named := s.leave(node, err); past.goesOn(named, isSourceError(err), s.server.Streams.Len()) {
			continue
		}
		if s.protocol.Failed != nil {
			s.protocol.Failed(err)
		}
		_, atLeast := Judge(err)
		s.pause.Wait(s.life, atLeast)
	}
}

// breathe waits when the last link has ended too soon. These pauses grow as long as the
// links end without having answered anything.
func (s *Stream[Out, In, K, A]) breathe() {
	if s.last == nil {
		return
	}
	s.Lock()
	soon, answered := time.Since(s.last.made) <= LongestPause, !s.last.heard.IsZero()
	s.Unlock()
	if !soon || answered {
		s.pause.Reset()
	}
	if soon {
		s.pause.Wait(s.life, 0)
	}
}

// search is what connectNow remembers of its tries.
type search struct {
	// replaced says that the server has refused a token and the client has got another.
	replaced bool
	// missed counts the nodes since the last pause that have not taken the stream, and
	// followed says that one of them has named the leader.
	missed   int
	followed bool
}

// goesOn reports whether the next node is asked without a pause: that is so until every
// node was asked. A leader that a node has named is asked in addition, but only one,
// because two nodes can name each other. A token source that fails has no next node.
func (s *search) goesOn(named, noToken bool, nodes int) bool {
	if named && !s.followed {
		s.followed = true
		return true
	}
	if s.missed++; s.missed < nodes && !noToken {
		return true
	}
	s.missed, s.followed = 0, false
	return false
}

// open opens a stream to a node. A token that the server refuses is replaced once.
func (s *Stream[Out, In, K, A]) open(node string, past *search) (*Link[Out, In, K, A], error) {
	for {
		token, err := s.server.Tokens.Get(s.life)
		if err != nil {
			return nil, err
		}
		l, err := s.openLink(node, token)
		if !errors.Is(err, domain.ErrUnauthorized) || !s.server.Tokens.Refused(token) || past.replaced {
			return l, err
		}
		past.replaced = true
	}
}

// Elsewhere is the refusal of a node that does not take the stream because it is not the
// leader.
type Elsewhere struct {
	// Leader is the node that takes it, if this one knows it.
	Leader string
	Err    error
}

func (e *Elsewhere) Error() string { return e.Err.Error() }

// Unwrap returns the refusal.
func (e *Elsewhere) Unwrap() error { return e.Err }

// leave goes on to another node: to the leader that this one has named, which leave
// reports, or to the next one. No node is to blame for a token source that fails.
func (s *Stream[Out, In, K, A]) leave(node string, err error) (named bool) {
	if isSourceError(err) {
		return false
	}
	var other *Elsewhere
	if errors.As(err, &other) && other.Leader != "" {
		s.server.Streams.Follow(node, other.Leader)
		return true
	}
	s.server.Streams.Leave(node)
	return false
}

// isSourceError reports whether err is that of the token source of the client.
func isSourceError(err error) bool {
	var failed *SourceError
	return errors.As(err, &failed)
}

// attach makes l the current link and sends what waits. The goroutines of the link begin
// only now, so that nothing comes from a link that is not attached.
func (s *Stream[Out, In, K, A]) attach(l *Link[Out, In, K, A]) {
	s.last, l.made = l, time.Now()
	s.Lock()
	defer s.Unlock()
	s.connecting, s.failed = false, nil
	s.current = l
	if s.protocol.Attached != nil {
		s.protocol.Attached(l)
	}
	for _, m := range s.takeWaiting() {
		l.push(m)
	}
	s.working.Go(l.write)
	s.working.Go(func() {
		l.read()
		s.ended(l)
	})
}

// takeWaiting returns the messages that wait, the first one first (locked).
func (s *Stream[Out, In, K, A]) takeWaiting() []*Message[Out, In, K, A] {
	messages := make([]*Message[Out, In, K, A], 0, len(s.waiting))
	for _, m := range s.waiting {
		messages = append(messages, m)
	}
	clear(s.waiting)
	inOrder(messages)
	return messages
}

func inOrder[Out, In any, K comparable, A any](messages []*Message[Out, In, K, A]) {
	slices.SortFunc(messages, func(a, b *Message[Out, In, K, A]) int { return cmp.Compare(a.number, b.number) })
}

// refuse tells everybody who waits that there will be no link. The next message makes
// the client try again.
func (s *Stream[Out, In, K, A]) refuse(err error) {
	s.Lock()
	defer s.Unlock()
	s.connecting = false
	for _, m := range s.takeWaiting() {
		m.answer(reply[A]{err: err})
	}
	if s.protocol.Refused != nil {
		s.protocol.Refused(err)
	}
}

// ended is called when a link has ended. What it owes goes out again on another one, or
// its callers are told.
func (s *Stream[Out, In, K, A]) ended(l *Link[Out, In, K, A]) {
	s.Lock()
	defer s.Unlock()
	if s.current == l {
		s.current = nil
		s.server.Logger.Debug("the stream to codeQ has ended", "addr", l.Node, "err", l.err)
		s.server.Streams.Leave(l.Node)
	}
	for _, m := range l.takeUnanswered() {
		mayBeDone := m.sent && !l.undone
		m.Unclear = m.Unclear || mayBeDone
		if mayBeDone && !m.Again {
			m.answer(reply[A]{err: &Failure{Sent: true, Err: l.err}})
			continue
		}
		m.sent = false
		s.submit(m)
	}
	if s.protocol.Ended != nil {
		s.protocol.Ended(l)
	}
}

// submit sends a message on the current link, or keeps it for the next one (locked).
func (s *Stream[Out, In, K, A]) submit(m *Message[Out, In, K, A]) {
	if s.current != nil {
		s.current.push(m)
		return
	}
	s.waiting[m.number] = m
	s.Connect()
}

// MoveOn leaves the node of a link that wants the client to go, for the leader if that is
// known. The link answers what it has got. undone says that it does not, and that nothing
// of it was done.
func (s *Stream[Out, In, K, A]) MoveOn(l *Link[Out, In, K, A], leader string, undone bool) {
	s.Lock()
	defer s.Unlock()
	l.undone = l.undone || undone
	if s.current != l {
		return
	}
	s.server.Logger.Debug("the node of codeQ gives the stream up", "addr", l.Node, "leader", leader)
	s.leave(l.Node, &Elsewhere{Leader: leader})
	s.Detach(l, s.silence)
	s.Connect()
}

// Detach closes a link and makes room for the next one (locked). The link has that long to
// answer what it owes.
func (s *Stream[Out, In, K, A]) Detach(l *Link[Out, In, K, A], within time.Duration) {
	if s.current != l {
		return
	}
	s.current = nil
	l.close()
	s.working.Go(func() {
		late := time.NewTimer(within)
		defer late.Stop()
		select {
		case <-l.over:
		case <-late.C:
			l.cut(errSilent)
		}
	})
}

// Call sends a message and returns its answer. It waits until there is one, until ctx
// ends, or until the stream is closed. A message is good for one call.
//
// When a link ends without the answer, a message with Again goes out on the next link, and
// has Unclear from then on. The error of a later refusal does not say that. For any other
// message the error is a Failure.
func (s *Stream[Out, In, K, A]) Call(ctx context.Context, m *Message[Out, In, K, A]) (answer A, err error) {
	if err := m.prepare(); err != nil {
		return answer, err
	}
	answered, _ := s.replies.Get().(chan reply[A])
	if answered == nil {
		answered = make(chan reply[A], 1)
	}
	m.answered = answered
	s.Lock()
	s.numbered++
	m.number = s.numbered
	s.submit(m)
	s.Unlock()
	select {
	case r := <-answered:
		s.replies.Put(answered) // a message has one reply
		return r.answer, r.err
	case <-ctx.Done():
		err = Ended(ctx)
	case <-s.life.Done():
		err = ErrClosed
	}
	s.Lock()
	defer s.Unlock()
	select {
	case r := <-answered: // at the last moment
		return r.answer, r.err
	default:
	}
	return answer, s.giveUp(m, err)
}

// giveUp takes a message back that nobody waits for any longer, because of err, and
// returns the error of its call (locked).
func (s *Stream[Out, In, K, A]) giveUp(m *Message[Out, In, K, A], err error) error {
	delete(s.waiting, m.number)
	m.gone = true
	if s.current == nil && s.failed != nil {
		err = &expired{ended: err, last: s.failed}
	}
	return &Failure{Sent: m.sent || m.Unclear, Err: err}
}

// answer gives a message its reply, the only one (locked).
func (m *Message[Out, In, K, A]) answer(r reply[A]) {
	if m.in == nil {
		m.answered <- r
		return
	}
	if m.has || m.gone {
		return
	}
	m.got, m.has = r, true
	m.in.replied(m)
}

// Batch is a set of messages that one caller sends at once and waits for. So they are in
// the queue of the writer at the same moment, and what Protocol.Together can join travels
// in one message. Their answers come as the server gives them, which is not at once when
// they went out in several messages. A batch can be used again once Wait has returned all
// of its messages.
type Batch[Out, In any, K comparable, A any] struct {
	// Messages are sent in this order. Each one is good for one batch.
	Messages []*Message[Out, In, K, A]

	// first is the number of the first message. The others have those after it, so the
	// number of a message says where in Messages it is.
	first uint64
	// replies has the places of the messages in Messages, in the order of their replies,
	// and count says how many of them have one. Whoever has the lock of the stream writes
	// them, and Wait reads what count says there is without it.
	replies []uint64
	count   atomic.Int32
	// seen is how many of them Wait has returned, and more gets a value with every reply.
	seen int
	more chan struct{}
}

// replied takes note that a message of the batch has its reply (locked).
func (b *Batch[Out, In, K, A]) replied(m *Message[Out, In, K, A]) {
	n := b.count.Load()
	b.replies[n] = m.number - b.first
	b.count.Store(n + 1)
	select {
	case b.more <- struct{}{}:
	default:
	}
}

// Send hands the messages of a batch to the writer. It does not wait for the answers:
// Wait does.
func (s *Stream[Out, In, K, A]) Send(b *Batch[Out, In, K, A]) {
	if b.more == nil {
		b.more = make(chan struct{}, 1)
	}
	for _, m := range b.Messages {
		m.in = b
		if err := m.prepare(); err != nil {
			m.got, m.has = reply[A]{err: err}, true
		}
	}
	s.Lock()
	defer s.Unlock()
	select {
	case <-b.more: // of the messages before these
	default:
	}
	b.seen, b.first = 0, s.numbered+1
	b.count.Store(0)
	b.replies = slices.Grow(b.replies[:0], len(b.Messages))[:len(b.Messages)]
	for _, m := range b.Messages {
		s.numbered++
		if m.number = s.numbered; m.has {
			b.replied(m) // it does not go out
			continue
		}
		s.submit(m)
	}
}

// Wait waits until messages of a batch have their replies that had none when it was sent,
// or when Wait has returned last, and returns where in Messages they are. Answer has the
// reply of each. Wait returns nothing once it has returned them all.
//
// As Call does, it gives up when ctx ends or the stream is closed. The messages without an
// answer have the error of a call that has given up then.
func (s *Stream[Out, In, K, A]) Wait(ctx context.Context, b *Batch[Out, In, K, A]) []uint64 {
	for {
		if n := int(b.count.Load()); n > b.seen {
			replied := b.replies[b.seen:n]
			b.seen = n
			return replied
		}
		if b.seen == len(b.Messages) {
			return nil
		}
		var err error
		select {
		case <-b.more:
			continue
		case <-ctx.Done():
			err = Ended(ctx)
		case <-s.life.Done():
			err = ErrClosed
		}
		s.Lock()
		for _, m := range b.Messages {
			if !m.has {
				m.got, m.has = reply[A]{err: s.giveUp(m, err)}, true
				b.replied(m)
			}
		}
		s.Unlock()
	}
}

// Answer returns what Call would have returned for a message of a batch that Wait has
// returned.
func (m *Message[Out, In, K, A]) Answer() (A, error) { return m.got.answer, m.got.err }
