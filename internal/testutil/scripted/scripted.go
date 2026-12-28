// Package scripted has servers whose part a test plays: nodes with a gRPC stream, and an
// HTTP API. They are in memory, so a test can run in the virtual time of testing/synctest
// and know to the millisecond when something happens.
package scripted

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/protoadapt"
)

// Within is how long a test waits for something that comes at once, or after the pauses
// of an outage.
const Within = time.Minute

// Service registers a service whose streams the function serves.
type Service[Out, In any] func(*grpc.Server, func(grpc.BidiStreamingServer[Out, In]) error)

// Stage is a set of nodes. Out are the messages of a client, and In those of a server.
type Stage[Out, In any] struct {
	// Opened, if set, is called with every new stream before the server reads from it.
	Opened func(*Side[Out, In])
	// Route, if set, returns the node that a new connection to address leads to, as a load
	// balancer has one address for all of them.
	Route func(address string) *Node[Out, In]

	t       *testing.T
	service Service[Out, In]
	nodes   map[string]*Node[Out, In] // by their addresses
}

// Node is a server.
type Node[Out, In any] struct {
	Address string
	// Came are the streams that clients have opened and that no test has taken yet.
	Came chan *Side[Out, In]

	t     *testing.T
	stage *Stage[Out, In]

	mu       sync.Mutex
	listener *bufconn.Listener
	server   *grpc.Server // nil while the node is down
	tries    int
}

// New returns nodes with the addresses 10.0.0.1:9091, 10.0.0.2:9091 and so on.
func New[Out, In any](t *testing.T, nodes int, service Service[Out, In]) *Stage[Out, In] {
	t.Helper()
	st := &Stage[Out, In]{t: t, service: service, nodes: map[string]*Node[Out, In]{}}
	for i := range nodes {
		n := &Node[Out, In]{t: t, stage: st, Address: address(i + 1), Came: make(chan *Side[Out, In], 64)}
		n.Start()
		t.Cleanup(n.Stop)
		st.nodes[n.Address] = n
	}
	return st
}

func address(i int) string { return fmt.Sprintf("10.0.0.%d:9091", i) }

// Node returns the first node for 1, and so on.
func (st *Stage[Out, In]) Node(i int) *Node[Out, In] { return st.nodes[address(i)] }

// Addresses returns those of all nodes, separated by commas.
func (st *Stage[Out, In]) Addresses() string {
	return strings.Join(slices.Sorted(maps.Keys(st.nodes)), ",")
}

// Next returns the next stream that a client opens to any of the nodes.
func (st *Stage[Out, In]) Next() *Side[Out, In] {
	st.t.Helper()
	cases := make([]reflect.SelectCase, 0, 1+len(st.nodes))
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(time.After(Within))})
	for _, n := range st.nodes {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(n.Came)})
	}
	chosen, came, _ := reflect.Select(cases)
	if chosen == 0 {
		st.t.Fatal("nobody has opened a stream")
	}
	return came.Interface().(*Side[Out, In])
}

// Dialer lets a client reach the nodes.
func (st *Stage[Out, In]) Dialer() grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
		n := st.nodes[address]
		if st.Route != nil {
			n = st.Route(address)
		}
		if n == nil {
			return nil, errors.New("no route to host")
		}
		n.mu.Lock()
		n.tries++
		listener, up := n.listener, n.server != nil
		n.mu.Unlock()
		if !up {
			return nil, errors.New("connection refused")
		}
		return listener.DialContext(ctx)
	})
}

// T returns the test that the node belongs to.
func (n *Node[Out, In]) T() *testing.T { return n.t }

// Start lets clients connect to a node. It serves their streams, unless services are named
// that it has in place of that.
func (n *Node[Out, In]) Start(services ...func(*grpc.Server)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listener = bufconn.Listen(1 << 20)
	n.server = grpc.NewServer(grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second})) // as the server has it
	if services == nil {
		services = append(services, func(s *grpc.Server) { n.stage.service(s, n.serve) })
	}
	for _, register := range services {
		register(n.server)
	}
	listener, server := n.listener, n.server
	go func() { _ = server.Serve(listener) }()
}

// Stop ends a node with all its streams. Nobody can connect until Start.
func (n *Node[Out, In]) Stop() {
	n.mu.Lock()
	server := n.server
	n.server = nil
	n.mu.Unlock()
	if server != nil {
		server.Stop()
	}
}

// Tries returns how often somebody has connected to the node.
func (n *Node[Out, In]) Tries() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.tries
}

// Next returns the next stream that a client opens.
func (n *Node[Out, In]) Next() *Side[Out, In] {
	n.t.Helper()
	select {
	case s := <-n.Came:
		return s
	case <-time.After(Within):
		n.t.Fatalf("nobody has opened a stream to %s", n.Address)
		return nil
	}
}

// Each lets f have every stream that a client opens, until the test is over.
func (n *Node[Out, In]) Each(f func(*Side[Out, In])) {
	over := make(chan struct{})
	n.t.Cleanup(func() { close(over) })
	go func() {
		for {
			select {
			case s := <-n.Came:
				f(s)
			case <-over:
				return
			}
		}
	}()
}

// Side is the server's side of one stream.
type Side[Out, In any] struct {
	Node *Node[Out, In]
	// First is the first message, the Hello.
	First *Out
	// Got are the messages after that. It is closed when the client has closed its side, or
	// the stream has ended.
	Got chan *Out
	// Over is closed when the stream has ended.
	Over chan struct{}
	// Take, if set, gets every message before Got. It reports whether it has dealt with it.
	Take func(*Out) bool
	// As is what the test has made of the side.
	As any

	stream grpc.BidiStreamingServer[Out, In]
	// ending ends the stream with a status.
	ending  chan error
	sending sync.Mutex
	reading sync.Mutex
	// gate, if set, holds up what the server reads until it is closed.
	gate chan struct{}
}

func (n *Node[Out, In]) serve(stream grpc.BidiStreamingServer[Out, In]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s := &Side[Out, In]{
		Node: n, First: first, stream: stream,
		Got: make(chan *Out, 1<<14), Over: make(chan struct{}), ending: make(chan error, 1),
	}
	defer close(s.Over)
	if n.stage.Opened != nil {
		n.stage.Opened(s)
	}
	go s.read()
	n.Came <- s
	select {
	case err := <-s.ending:
		return err
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

func (s *Side[Out, In]) read() {
	defer close(s.Got)
	for {
		event, err := s.stream.Recv()
		if err != nil {
			return
		}
		s.reading.Lock()
		gate := s.gate
		s.reading.Unlock()
		if gate != nil {
			<-gate
		}
		if s.Take == nil || !s.Take(event) {
			s.Got <- event
		}
	}
}

// Hold lets the server read no more than one message until goOn is called. What the client
// sends piles up on its side.
func (s *Side[Out, In]) Hold() (goOn func()) {
	gate := make(chan struct{})
	s.reading.Lock()
	defer s.reading.Unlock()
	s.gate = gate
	return func() {
		s.reading.Lock()
		defer s.reading.Unlock()
		s.gate = nil
		close(gate)
	}
}

// Send sends an event to the client. It does nothing once the stream has ended.
func (s *Side[Out, In]) Send(event *In) {
	s.sending.Lock()
	defer s.sending.Unlock()
	_ = s.stream.Send(event)
}

// End ends the stream with a status that has these details.
func (s *Side[Out, In]) End(code codes.Code, details ...protoadapt.MessageV1) {
	st := status.New(code, "ended by the test")
	if len(details) > 0 {
		st, _ = st.WithDetails(details...)
	}
	s.ending <- st.Err()
}

// Ended reports whether the client has given the stream up, or the server.
func (s *Side[Out, In]) Ended() bool { return s.stream.Context().Err() != nil }

// Next returns the next message of the client.
func (s *Side[Out, In]) Next() *Out {
	s.Node.t.Helper()
	select {
	case event, open := <-s.Got:
		if !open {
			s.Node.t.Fatalf("the client has closed its stream to %s", s.Node.Address)
		}
		return event
	case <-time.After(Within):
		s.Node.t.Fatal("the client sends nothing more")
	}
	return nil
}

// Quiet fails the test when the client sends anything for the time d.
func (s *Side[Out, In]) Quiet(d time.Duration) {
	s.Node.t.Helper()
	select {
	case event, open := <-s.Got:
		s.Node.t.Fatalf("the client sent %v (its side is open: %v), want nothing", event, open)
	case <-time.After(d):
	}
}

// Closed waits until the client has closed its side, and fails the test when it sends
// something before that. The stream then ends well.
func (s *Side[Out, In]) Closed() {
	s.Node.t.Helper()
	select {
	case event, open := <-s.Got:
		if open {
			s.Node.t.Fatalf("the client sent %v, want the end of its side", event)
		}
	case <-time.After(Within):
		s.Node.t.Fatal("the client does not close its side")
	}
	s.End(codes.OK)
	<-s.Over
}
