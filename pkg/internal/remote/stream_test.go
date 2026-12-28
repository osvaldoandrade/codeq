package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests speak with the messages of the producer stream.
type (
	testStream   = Stream[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.CreateAck]
	testLink     = Link[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.CreateAck]
	testMessage  = Message[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.CreateAck]
	testProtocol = Protocol[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.CreateAck]
	side         = scripted.Side[producerv1.ProducerEvent, producerv1.ServerEvent]
)

type service struct {
	producerv1.UnimplementedProducerStreamServer
	serve func(producerv1.ProducerStream_StreamServer) error
}

func (s service) Stream(stream producerv1.ProducerStream_StreamServer) error { return s.serve(stream) }

// line is a client of scripted nodes, and what it was told.
type line struct {
	*testStream
	*scripted.Stage[producerv1.ProducerEvent, producerv1.ServerEvent]
	t       *testing.T
	refused []error
	failed  []error
	links   int // that have begun and not ended
}

const testSilence = 15 * time.Second

// onLine runs a test with a client of these nodes in virtual time. addr is Settings.Addr,
// or nothing for all nodes.
func onLine(t *testing.T, nodes int, settings Settings, test func(*line)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		c := &line{t: t, Stage: scripted.New(t, nodes, func(s *grpc.Server, serve func(producerv1.ProducerStream_StreamServer) error) {
			producerv1.RegisterProducerStreamServer(s, service{serve: serve})
		})}
		if settings.Addr == "" {
			settings.Addr = c.Addresses()
		}
		if settings.TokenSource == nil {
			settings.Token = "secret"
		}
		settings.Insecure, settings.Logger = true, slog.New(slog.DiscardHandler)
		settings.DialOptions = []grpc.DialOption{c.Dialer()}
		server, err := settings.Remote()
		if err != nil {
			t.Fatal(err)
		}
		c.testStream = NewStream(context.Background(), server, testSilence, testProtocol{
			Kind: "producer",
			Open: func(ctx context.Context, conn *grpc.ClientConn) (grpc.BidiStreamingClient[producerv1.ProducerEvent, producerv1.ServerEvent], error) {
				return producerv1.NewProducerStreamClient(conn).Stream(ctx)
			},
			Hello: func(token string) *producerv1.ProducerEvent {
				return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}
			},
			Greeting: func(first *producerv1.ServerEvent) (int64, error) {
				if e := first.GetError(); e != nil {
					return 0, &Elsewhere{Leader: e.LeaderAddr, Err: WhyNot(false, e.Refusal)}
				}
				if first.GetHelloAck() == nil {
					return 0, &Failure{Err: errors.New("this is no greeting")}
				}
				return first.GetHelloAck().MaxMessageBytes, nil
			},
			Event: func(l *testLink, event *producerv1.ServerEvent) {
				switch {
				case event.GetCreateAck() != nil:
					l.Answered(event.GetCreateAck().Seq, event.GetCreateAck())
				case event.GetDrain() != nil:
					c.MoveOn(l, event.GetDrain().LeaderAddr, false)
				case event.GetError() != nil:
					c.MoveOn(l, event.GetError().LeaderAddr, true)
				}
			},
			Final: func(err error) bool {
				verdict, _ := Judge(err)
				return verdict == Refused
			},
			Attached: func(*testLink) { c.links++ },
			Ended:    func(*testLink) { c.links-- },
			Refused:  func(err error) { c.refused = append(c.refused, err) },
			Failed:   func(err error) { c.failed = append(c.failed, err) },
		})
		test(c)
		c.Close()
		if c.links != 0 {
			t.Errorf("%d links have not ended", c.links)
		}
	})
}

// create is a message with this number.
func create(seq uint64) *producerv1.ProducerEvent {
	return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: seq, Command: "WORK"}}}
}

// called is a call in a goroutine of its own.
type called struct {
	message *testMessage
	over    chan struct{}
	answer  *producerv1.CreateAck
	err     error
}

// call sends create(seq), and returns once it has got as far as it can.
func (c *line) call(ctx context.Context, seq uint64, again bool) *called {
	got := &called{message: &testMessage{Body: create(seq), Key: seq, Again: again}, over: make(chan struct{})}
	go func() {
		defer close(got.over)
		got.answer, got.err = c.Call(ctx, got.message)
	}()
	synctest.Wait()
	return got
}

// wait returns the error of the call.
func (c *called) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-c.over:
		return c.err
	case <-time.After(scripted.Within):
		t.Fatal("the call does not return")
		return nil
	}
}

func (c *called) isOver() bool {
	select {
	case <-c.over:
		return true
	default:
		return false
	}
}

func welcome(s *side) *side {
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_HelloAck{HelloAck: &producerv1.HelloAck{MaxMessageBytes: 1 << 20}}})
	return s
}

func acknowledge(s *side, seq uint64) {
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAck{CreateAck: &producerv1.CreateAck{Seq: seq, Ok: true, TaskId: fmt.Sprint("t-", seq)}}})
}

// got returns the numbers of the next n messages.
func got(s *side, n int) []uint64 {
	seqs := make([]uint64, n)
	for i := range seqs {
		seqs[i] = s.Next().GetCreate().GetSeq()
	}
	return seqs
}

// What had no answer when a link ends goes out on the next one, in the order of the calls
// and before what has come since. What nobody waits for does not.
func TestMessagesAreSentAgainInTheirOrder(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		n := c.Node(1)
		var calls []*called
		for seq := range uint64(20) {
			ctx, cancel := c.t.Context(), func() {}
			if seq == 7 {
				ctx, cancel = context.WithTimeout(ctx, time.Second)
			}
			defer cancel()
			calls = append(calls, c.call(ctx, seq, true))
		}
		s := welcome(n.Next())
		got(s, 20)
		acknowledge(s, 3)
		acknowledge(s, 11)
		if calls[3].wait(t) != nil || calls[3].answer.TaskId != "t-3" || calls[11].wait(t) != nil {
			t.Fatalf("the calls returned %v and %v", calls[3].err, calls[11].err)
		}
		n.Stop()
		time.Sleep(2 * time.Second) // the eighth gives up
		for seq := uint64(20); seq < 25; seq++ {
			calls = append(calls, c.call(c.t.Context(), seq, seq%2 == 0))
		}
		n.Start()
		s = welcome(n.Next())
		want := []uint64{0, 1, 2, 4, 5, 6, 8, 9, 10, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24}
		if seqs := got(s, len(want)); !slices.Equal(seqs, want) {
			t.Errorf("the server got %v again, want %v", seqs, want)
		}
		for _, seq := range want {
			acknowledge(s, seq)
			if err := calls[seq].wait(t); err != nil || calls[seq].message.Unclear != (seq < 20) {
				t.Errorf("call %d returned %v, and may have been applied twice: %v", seq, err, calls[seq].message.Unclear)
			}
		}
		if !errors.Is(calls[7].wait(t), domain.ErrOutcomeUnknown) || !errors.Is(calls[7].err, context.DeadlineExceeded) {
			t.Errorf("the call that gave up returned %v", calls[7].err)
		}
	})
}

// A message that must not be applied twice goes out once, unless the server says that it
// has done nothing about it.
func TestAMessageThatIsSentOnce(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		n := c.Node(1)
		first := c.call(c.t.Context(), 1, false)
		s := welcome(n.Next())
		got(s, 1)
		s.End(codes.Unavailable)
		if err := first.wait(t); !errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), "10.0.0.1:9091") {
			t.Errorf("the call returned %v", err)
		}

		second := c.call(c.t.Context(), 2, false)
		s = welcome(n.Next())
		got(s, 1)
		s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{}}})
		s.End(codes.Unavailable)
		s = welcome(n.Next())
		got(s, 1)
		acknowledge(s, 2)
		if err := second.wait(t); err != nil || second.message.Unclear {
			t.Errorf("the call returned %v, and may have been applied twice: %v", err, second.message.Unclear)
		}
	})
}

// A call that ends before its message goes out takes that back, and says so. The error has
// what the client has tried last.
func TestACallThatGivesUp(t *testing.T) {
	t.Run("without a node", func(t *testing.T) {
		onLine(t, 1, Settings{}, func(c *line) {
			n := c.Node(1)
			n.Stop()
			ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
			defer cancel()
			err := c.call(ctx, 1, true).wait(t)
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), "; the last try: 10.0.0.1:9091: ") || !strings.Contains(err.Error(), "connection refused") {
				t.Errorf("the call returned %v", err)
			}
			n.Start()
			welcome(n.Next()).Quiet(time.Hour)
			if len(c.failed) == 0 {
				t.Error("nobody was told that no node answers")
			}
		})
	})
	t.Run("in a queue that does not move", func(t *testing.T) {
		onLine(t, 1, Settings{}, func(c *line) {
			waiting := c.call(c.t.Context(), 1, true)
			s := welcome(c.Node(1).Next())
			got(s, 1)
			goOn := s.Hold()
			large := func(seq uint64) *testMessage {
				body := create(seq)
				body.GetCreate().Payload = make([]byte, 1<<19)
				return &testMessage{Body: body, Key: seq, Again: true}
			}
			ctx, cancel := context.WithTimeout(c.t.Context(), time.Second)
			defer cancel()
			errs := make([]error, 40)
			for i := range errs {
				go func() { _, errs[i] = c.Call(ctx, large(uint64(i)+2)) }()
				synctest.Wait() // the stream takes everything that waits at that time
			}
			time.Sleep(2 * time.Second)
			goOn()
			acknowledge(s, 1)
			if err := waiting.wait(t); err != nil {
				t.Errorf("the first call returned %v", err)
			}
			after := map[uint64]bool{}
			for {
				synctest.Wait()
				if len(s.Got) == 0 {
					break
				}
				after[s.Next().GetCreate().GetSeq()] = true
			}
			if len(after) == 0 || len(after) == len(errs) {
				c.t.Fatalf("the server got %d of %d messages, so the test is not worth much", len(after), len(errs))
			}
			for i, err := range errs {
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) != after[uint64(i)+2] {
					t.Errorf("the server got message %d: %v, and its call returned %v", i+2, after[uint64(i)+2], err)
				}
			}
		})
	})
}

// A node that owes answers and gives none is left. One that is busy is not, as long as it
// does not owe the same answer for too long.
func TestANodeThatOwesAnswers(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		n := c.Node(1)
		c.call(c.t.Context(), 1, true)
		s := welcome(n.Next())
		got(s, 1)
		began := time.Now()
		s = welcome(n.Next())
		if took := time.Since(began); took < testSilence || took > testSilence+time.Second {
			t.Errorf("a silent node was left after %v, want %v", took, testSilence)
		}

		got(s, 1)
		began = time.Now()
		seq := uint64(2)
		for len(n.Came) == 0 {
			c.call(c.t.Context(), seq, true)
			time.Sleep(testSilence / 3)
			if len(s.Got) > 0 {
				acknowledge(s, got(s, 1)[0])
			}
			seq++
		}
		if took := time.Since(began); took < impatience*testSilence || took > (impatience+1)*testSilence {
			t.Errorf("a busy node was left after %v, want %v", took, impatience*testSilence)
		}
		s = welcome(n.Next())
		if first := got(s, 1)[0]; first != 1 {
			t.Errorf("the next node got message %d first", first)
		}
		acknowledge(s, 1)
		for synctest.Wait(); len(s.Got) > 0; synctest.Wait() {
			acknowledge(s, got(s, 1)[0])
		}
		s.Quiet(time.Hour) // nothing is owed, so nobody minds the silence
		c.call(c.t.Context(), 1000, true)
		time.Sleep(testSilence - time.Second)
		if s.Ended() {
			t.Error("the silence of the hour before was held against the node")
		}
	})
}

// The refusal of a client reaches everybody who waits. The next call asks again.
func TestAClientThatIsRefused(t *testing.T) {
	noPermission := &producerv1.Refusal{Code: "forbidden", Message: "not a producer"}
	for name, c := range map[string]struct {
		answer func(*side)
		want   error
		text   string
	}{
		"a refusal": {func(s *side) { s.End(codes.PermissionDenied, noPermission) }, domain.ErrForbidden, "10.0.0.1:9091: forbidden: not a producer"},
		"a token":   {func(s *side) { s.End(codes.Unauthenticated) }, domain.ErrUnauthorized, "unauthorized: 10.0.0.1:9091: ended by the test"},
		"no right":  {func(s *side) { s.End(codes.PermissionDenied) }, domain.ErrForbidden, "forbidden: 10.0.0.1:9091: ended by the test"},
		"another service": {
			func(s *side) { s.End(codes.Unimplemented) }, nil, "10.0.0.1:9091 is not the producer stream of a codeQ server of v0.9.0 or later: ended by the test",
		},
	} {
		t.Run(name, func(t *testing.T) {
			onLine(t, 1, Settings{}, func(l *line) {
				n := l.Node(1)
				first, second := l.call(l.t.Context(), 1, true), l.call(l.t.Context(), 2, false)
				c.answer(n.Next())
				for _, call := range []*called{first, second} {
					if err := call.wait(t); c.want != nil && !errors.Is(err, c.want) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.HasSuffix(fmt.Sprint(err), c.text) {
						t.Errorf("the call returned %v, want %q", err, c.text)
					}
				}
				third := l.call(l.t.Context(), 3, true)
				s := welcome(n.Next())
				got(s, 1)
				acknowledge(s, 3)
				if err := third.wait(t); err != nil || len(l.refused) != 1 || len(l.failed) != 0 {
					t.Errorf("the next call returned %v, and the client was refused %v and failed %v", err, l.refused, l.failed)
				}
			})
		})
	}
}

// The next link follows after a short pause as long as each one has answered something.
// The pauses grow when the links end at once and do nothing.
func TestThePauseBetweenLinks(t *testing.T) {
	for name, tc := range map[string]struct {
		answers     bool
		lives       time.Duration
		least, most time.Duration // of the pause after ten such links
	}{
		"they answer nothing":            {least: LongestPause / 2, most: LongestPause},
		"they answer something":          {answers: true, least: firstPause / 2, most: firstPause},
		"they live for a while":          {lives: LongestPause + time.Second},
		"they do both":                   {answers: true, lives: LongestPause + time.Second},
		"they do not live for long":      {lives: LongestPause - time.Second, least: LongestPause / 2, most: LongestPause},
		"they answer and end after that": {answers: true, lives: LongestPause - time.Second, least: firstPause / 2, most: firstPause},
	} {
		onLine(t, 1, Settings{}, func(c *line) {
			call := c.call(c.t.Context(), 99, true)
			var pause time.Duration
			for range 10 {
				ended := time.Now()
				s := c.Next()
				pause = time.Since(ended)
				welcome(s).Next()
				if tc.answers {
					one := c.call(c.t.Context(), 1, false)
					acknowledge(s, got(s, 1)[0])
					if err := one.wait(c.t); err != nil {
						c.t.Error(err)
					}
				}
				time.Sleep(tc.lives)
				s.End(codes.Unavailable)
			}
			if pause < tc.least || pause > tc.most {
				c.t.Errorf("%s: the pause is %v, want %v to %v", name, pause, tc.least, tc.most)
			}
			s := welcome(c.Next())
			acknowledge(s, got(s, 1)[0])
			if err := call.wait(c.t); err != nil {
				c.t.Error(err)
			}
		})
	}
}

// What passes at one node is tried at the next one, and with another token.
func TestTheSearchForANode(t *testing.T) {
	busy := &producerv1.Refusal{Code: "auth_unavailable", RetryAfter: durationpb.New(time.Second)}
	leader := func(s *side) {
		s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{LeaderAddr: "10.0.0.3:9091", Refusal: &producerv1.Refusal{Code: "not_leader"}}}})
	}
	for name, answer := range map[string]func(*side){
		"it came too late":      func(s *side) { s.End(codes.DeadlineExceeded) },
		"the check has failed":  func(s *side) { s.End(codes.Unavailable, busy) },
		"it ended":              func(s *side) { s.End(codes.OK) },
		"something else":        func(s *side) { acknowledge(s, 1) },
		"it is not the leader":  leader,
		"it says nothing":       func(*side) {},
		"the token has expired": func(s *side) { s.End(codes.Unauthenticated) },
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			source := func(context.Context, string) (string, error) {
				asked++
				return fmt.Sprint("token-", asked), nil
			}
			onLine(t, 3, Settings{Addr: "10.0.0.1:9091", TokenSource: source}, func(l *line) {
				n, to := l.Node(1), l.Node(1)
				if name == "it is not the leader" {
					to = l.Node(3)
				}
				call := l.call(l.t.Context(), 1, true)
				first := n.Next()
				answer(first)
				s := welcome(to.Next())
				if token := s.First.GetHello().Token; (token == "token-2") != (name == "the token has expired") {
					t.Errorf("the client came with %q", token)
				}
				got(s, 1)
				acknowledge(s, 1)
				if err := call.wait(t); err != nil || len(l.refused) > 0 {
					t.Errorf("the call returned %v, and the client was refused with %v", err, l.refused)
				}
			})
		})
	}
}

// A load balancer leads a connection to one node for as long as it lasts. The next try
// after a node that takes no stream, or that ends the one it has, needs another connection:
// a node that was removed from the cluster goes on running, and would refuse every stream.
func TestANodeBehindALoadBalancer(t *testing.T) {
	for name, refuse := range map[string]func(*side){
		"it takes no stream":    func(s *side) { s.End(codes.Unavailable) },
		"it ends the stream":    func(s *side) { welcome(s).End(codes.Unavailable) },
		"it ends it with calls": func(s *side) { got(welcome(s), 1); s.End(codes.Unavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			onLine(t, 2, Settings{Addr: "10.0.0.9:9091"}, func(l *line) {
				removed, member := l.Node(1), l.Node(2)
				var connections atomic.Int32
				l.Route = func(string) *scripted.Node[producerv1.ProducerEvent, producerv1.ServerEvent] {
					if connections.Add(1) == 1 {
						return removed
					}
					return member
				}
				removed.Each(refuse)
				call := l.call(l.t.Context(), 1, true)
				s := welcome(member.Next())
				got(s, 1)
				acknowledge(s, 1)
				if err := call.wait(t); err != nil || connections.Load() != 2 {
					t.Errorf("the call returned %v after %d connections", err, connections.Load())
				}
				s.Quiet(time.Hour)
			})
		})
	}
}

// A token source that has no token is a final error for a client that says so.
func TestATokenSourceWithoutAToken(t *testing.T) {
	onLine(t, 1, Settings{TokenSource: func(context.Context, string) (string, error) { return "", io.ErrUnexpectedEOF }}, func(c *line) {
		if err := c.call(c.t.Context(), 1, true).wait(t); !errors.Is(err, io.ErrUnexpectedEOF) || c.Node(1).Tries() > 0 {
			t.Errorf("the call returned %v after %d connections", err, c.Node(1).Tries())
		}
	})
}

// A node that wants to be left answers what it has got, while the next calls go to the
// leader that it has named.
func TestANodeThatWantsToBeLeft(t *testing.T) {
	onLine(t, 2, Settings{Addr: "10.0.0.1:9091"}, func(c *line) {
		first := c.call(c.t.Context(), 1, true)
		old := welcome(c.Node(1).Next())
		got(old, 1)
		old.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Drain{Drain: &producerv1.Drain{LeaderAddr: "10.0.0.2:9091"}}})
		s := welcome(c.Node(2).Next())
		second := c.call(c.t.Context(), 2, true)
		got(s, 1)
		acknowledge(s, 2)
		if err := second.wait(t); err != nil || first.isOver() {
			t.Errorf("the second call returned %v, and the first one: %v", err, first.err)
		}
		acknowledge(old, 1)
		if err := first.wait(t); err != nil {
			t.Errorf("the first call returned %v", err)
		}
		old.Closed()
		s.Quiet(time.Hour)
	})
}

// A node that does not answer after that is cut off, and the message goes to the other one.
func TestANodeThatWantsToBeLeftAndFallsSilent(t *testing.T) {
	onLine(t, 2, Settings{Addr: "10.0.0.1:9091"}, func(c *line) {
		call := c.call(c.t.Context(), 1, true)
		old := welcome(c.Node(1).Next())
		got(old, 1)
		began := time.Now()
		old.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Drain{Drain: &producerv1.Drain{LeaderAddr: "10.0.0.2:9091"}}})
		s := welcome(c.Node(2).Next())
		got(s, 1)
		if took := time.Since(began); took != testSilence {
			t.Errorf("the message went to the other node after %v, want %v", took, testSilence)
		}
		acknowledge(s, 1)
		if err := call.wait(t); err != nil || !call.message.Unclear {
			t.Errorf("the call returned %v, and may have been applied twice: %v", err, call.message.Unclear)
		}
	})
}

// A message that cannot be encoded fails alone. The stream and what else is on it go on.
func TestAMessageThatCannotBeSent(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		first := c.call(c.t.Context(), 1, true)
		s := welcome(c.Node(1).Next())
		body := create(2)
		body.GetCreate().Command = "\xff"
		if _, err := c.Call(c.t.Context(), &testMessage{Body: body, Key: 2, Again: true}); !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("the call returned %v", err)
		}
		got(s, 1)
		acknowledge(s, 1)
		if err := first.wait(t); err != nil {
			t.Errorf("the other call returned %v", err)
		}
		s.Quiet(time.Hour)
	})
}

func TestAMessageThatIsTooLarge(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		body := create(1)
		body.GetCreate().Payload = make([]byte, 1<<20)
		large := make(chan error, 1)
		go func() {
			_, err := c.Call(c.t.Context(), &testMessage{Body: body, Key: 1})
			large <- err
		}()
		s := welcome(c.Node(1).Next())
		if err := <-large; !errors.Is(err, domain.ErrPayloadTooLarge) || !strings.Contains(err.Error(), "1048576") {
			t.Errorf("the call returned %v", err)
		}
		s.Quiet(time.Minute)
	})
}

// The end of the stream is that of its calls. Nobody has asked their own contexts to end.
func TestTheEndOfAStream(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		sent := c.call(c.t.Context(), 1, true)
		got(welcome(c.Node(1).Next()), 1)
		c.Node(1).Stop()
		synctest.Wait()
		waiting := c.call(c.t.Context(), 2, true)
		c.Close()
		c.Close()
		if err := sent.wait(t); !errors.Is(err, ErrClosed) || !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("a call that was sent returned %v", err)
		}
		if err := waiting.wait(t); !errors.Is(err, ErrClosed) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("a call that was not sent returned %v", err)
		}
		if err := c.call(c.t.Context(), 3, true).wait(t); !errors.Is(err, ErrClosed) {
			t.Errorf("a call after the end returned %v", err)
		}
	})
}

// Answers belong to the messages in the order in which these went out, whatever became of
// their callers.
func TestAnswersToTheSameKey(t *testing.T) {
	onLine(t, 1, Settings{}, func(c *line) {
		ctx, cancel := context.WithTimeout(c.t.Context(), time.Second)
		defer cancel()
		var calls [3]*called
		for i := range calls {
			waits := c.t.Context()
			if i == 1 {
				waits = ctx
			}
			calls[i] = c.call(waits, 5, true)
		}
		s := welcome(c.Node(1).Next())
		got(s, 3)
		time.Sleep(2 * time.Second)
		for _, id := range []string{"first", "second", "third", "nobody's"} {
			s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAck{CreateAck: &producerv1.CreateAck{Seq: 5, Ok: true, TaskId: id}}})
		}
		if calls[0].wait(t) != nil || calls[0].answer.TaskId != "first" || calls[2].wait(t) != nil || calls[2].answer.TaskId != "third" {
			t.Errorf("the answers are %v and %v", calls[0].answer, calls[2].answer)
		}
		if err := calls[1].wait(t); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the second call returned %v", err)
		}
	})
}

// An answer that is not ok is a failure, also when it does not say why.
func TestWhyNot(t *testing.T) {
	var none *producerv1.Refusal
	if err := WhyNot(true, none); err != nil {
		t.Errorf("a good answer is the refusal %v", err)
	}
	if err := WhyNot(false, none); !errors.Is(err, domain.ErrInternal) {
		t.Errorf("the refusal is %v", err)
	}
	why := &producerv1.Refusal{Code: "rate_limited", Message: "slowly", RetryAfter: durationpb.New(3 * time.Second)}
	var refusal *domain.Error
	if err := WhyNot(false, why); !errors.As(err, &refusal) || *refusal != (domain.Error{Code: "rate_limited", Message: "slowly", RetryAfter: 3 * time.Second}) {
		t.Errorf("the refusal is %+v", err)
	}
}
