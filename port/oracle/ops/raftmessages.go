//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/raft"
)

// The messages are those of the transport of the server, on connections that lead to nobody.
// The fields of a message have the names of the library, and bytes are in base64.
var raftMessageOps = []Op{
	{
		Name: "raft.request", In: "kind message state", Out: "bytes",
		From: "internal/raft.transportOn; kind is one of append_entries, request_vote, request_pre_vote, install_snapshot, which the state follows, and timeout_now. The group and the greeting come before the first one on a connection: raft.greeting",
		Do:   writtenRequest,
	},
	{
		Name: "raft.read_request", In: "bytes", Out: "kind message state", From: "internal/raft.transportOn, as a member gets it; a request that cannot be read ends the connection",
		Do: readRequest,
	},
	{
		Name: "raft.answer", In: "kind error message", Out: "bytes", From: "internal/raft.transportOn",
		Do: writtenAnswer,
	},
	{
		Name: "raft.read_answer", In: "kind bytes", Out: "message", From: "internal/raft.transportOn, as the member gets it that has asked",
		Do: readAnswer,
	},
	{
		Name: "raft.connection", In: "group", Out: "bytes", From: "internal/raft.MuxAcceptor.RegisterGroup and the Dial of its layer: what a connection to the group of a shard begins with, before the greeting",
		Do: connection,
	},
}

// kindOf returns an empty request and an empty answer of a kind, and what sends it.
func kindOf(name string) (kind, error) {
	all := map[string]kind{
		"append_entries": {new(hraft.AppendEntriesRequest), new(hraft.AppendEntriesResponse), func(t raftTransport, k kind, _ io.Reader) error {
			return t.AppendEntries("b", "b", k.request.(*hraft.AppendEntriesRequest), k.answer.(*hraft.AppendEntriesResponse))
		}},
		"request_vote": {new(hraft.RequestVoteRequest), new(hraft.RequestVoteResponse), func(t raftTransport, k kind, _ io.Reader) error {
			return t.RequestVote("b", "b", k.request.(*hraft.RequestVoteRequest), k.answer.(*hraft.RequestVoteResponse))
		}},
		"request_pre_vote": {new(hraft.RequestPreVoteRequest), new(hraft.RequestPreVoteResponse), func(t raftTransport, k kind, _ io.Reader) error {
			return t.RequestPreVote("b", "b", k.request.(*hraft.RequestPreVoteRequest), k.answer.(*hraft.RequestPreVoteResponse))
		}},
		"install_snapshot": {new(hraft.InstallSnapshotRequest), new(hraft.InstallSnapshotResponse), func(t raftTransport, k kind, state io.Reader) error {
			return t.InstallSnapshot("b", "b", k.request.(*hraft.InstallSnapshotRequest), k.answer.(*hraft.InstallSnapshotResponse), state)
		}},
		"timeout_now": {new(hraft.TimeoutNowRequest), new(hraft.TimeoutNowResponse), func(t raftTransport, k kind, _ io.Reader) error {
			return t.TimeoutNow("b", "b", k.request.(*hraft.TimeoutNowRequest), k.answer.(*hraft.TimeoutNowResponse))
		}},
	}
	if k, known := all[name]; known {
		return k, nil
	}
	return kind{}, errors.New("no kind of message " + name)
}

type kind struct {
	request, answer any
	send            func(t raftTransport, k kind, state io.Reader) error
}

func nameOf(request any) string {
	switch request.(type) {
	case *hraft.AppendEntriesRequest:
		return "append_entries"
	case *hraft.RequestVoteRequest:
		return "request_vote"
	case *hraft.RequestPreVoteRequest:
		return "request_pre_vote"
	case *hraft.InstallSnapshotRequest:
		return "install_snapshot"
	default:
		return "timeout_now"
	}
}

// raftTransport is what the library asks of a transport.
type raftTransport interface {
	hraft.Transport
	hraft.WithPreVote
	hraft.WithClose
}

// line is a connection whose other end has said all that it will ever say.
type line struct {
	net.Conn // none, for the methods that nobody calls

	from   io.Reader
	mu     sync.Mutex
	to     bytes.Buffer
	closed chan struct{}
	once   sync.Once
}

func newLine(from []byte) *line {
	return &line{from: bytes.NewReader(from), closed: make(chan struct{})}
}

// Read reads what the other end has said.
func (l *line) Read(p []byte) (int, error) { return l.from.Read(p) }

// Write writes down what this end says.
func (l *line) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.to.Write(p)
}

// Close ends the connection.
func (l *line) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *line) written() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.to.Bytes())
}

// RemoteAddr is an address without a meaning.
func (l *line) RemoteAddr() net.Addr { return place("b") }

// SetDeadline does nothing: nobody waits here.
func (l *line) SetDeadline(time.Time) error { return nil }

type place string

// Network is the name of no network.
func (place) Network() string { return "none" }

// String is the address.
func (p place) String() string { return string(p) }

// lines is a network in which every connection is the same.
type lines struct {
	called   *line
	accepted chan *line
	closed   chan struct{}
	once     sync.Once
}

// Accept returns the connections that come.
func (l *lines) Accept() (net.Conn, error) {
	select {
	case c := <-l.accepted:
		return c, nil
	case <-l.closed:
		return nil, errors.New("closed")
	}
}

// Dial connects to anybody.
func (l *lines) Dial(hraft.ServerAddress, time.Duration) (net.Conn, error) { return l.called, nil }

// Close ends the listening.
func (l *lines) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr is the address of this node.
func (l *lines) Addr() net.Addr { return place("a") }

// onLine is the transport of the server with a line to and a line from the others.
func onLine(called, accepted *line) raftTransport {
	network := &lines{called: called, accepted: make(chan *line, 1), closed: make(chan struct{})}
	if accepted != nil {
		network.accepted <- accepted
	}
	//nolint:forcetypeassert // the library asks for the same methods.
	return any(transportOn(network, raft.Config{SelfID: "a"})).(raftTransport)
}

// messageIn reads a message into an empty one.
func (a Args) messageIn(i int, empty any) {
	if err := json.Unmarshal(a.Bytes(i), empty); err != nil {
		panic(badQuestion(err.Error()))
	}
}

func writtenRequest(in Args) Answer {
	k := number(in, 0, kindOf)
	in.messageIn(1, k.request)
	return ok(k.sent(in.Bytes(2)))
}

// sent is what the transport writes for a request.
func (k kind) sent(state []byte) []byte {
	to := newLine(nil)
	transport := onLine(to, nil)
	defer func() { _ = transport.Close() }()
	_ = k.send(transport, k, bytes.NewReader(state)) // nobody answers
	return to.written()
}

// received hands the bytes of a request to the transport and returns what it makes of them. The
// answer, which the transport waits for, comes from respond.
func received(from []byte, respond func(hraft.RPC)) (written []byte) {
	to := newLine(from)
	transport := onLine(nil, to)
	defer func() { _ = transport.Close() }()
	for {
		select {
		case request := <-transport.Consumer():
			respond(request)
		case <-to.closed:
			return to.written()
		}
	}
}

func readRequest(in Args) Answer {
	var requests []any
	received(in.Bytes(0), func(request hraft.RPC) {
		var state []byte
		if request.Reader != nil {
			state, _ = io.ReadAll(request.Reader)
		}
		requests = append(requests, nameOf(request.Command), encoded(request.Command), state)
		request.Respond(new(hraft.TimeoutNowResponse), nil)
	})
	if requests == nil {
		return refused(errors.New("the connection ends"))
	}
	return ok(requests...)
}

func writtenAnswer(in Args) Answer {
	k := number(in, 0, kindOf)
	in.messageIn(2, k.answer)
	var failed error
	if text := in.Text(1); text != "" {
		failed = errors.New(text)
	}
	return ok(received(k.sent(nil), func(request hraft.RPC) { request.Respond(k.answer, failed) }))
}

func readAnswer(in Args) Answer {
	k := number(in, 0, kindOf)
	transport := onLine(newLine(in.Bytes(1)), nil)
	defer func() { _ = transport.Close() }()
	if err := k.send(transport, k, strings.NewReader("")); err != nil {
		return refused(err)
	}
	return ok(encoded(k.answer))
}

func connection(in Args) Answer {
	listener, err := new(net.ListenConfig).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer func() { _ = listener.Close() }()
	node, err := raft.NewMuxAcceptor("127.0.0.1:0", nil)
	if err != nil {
		panic(err)
	}
	defer func() { _ = node.Close() }()
	group, err := node.RegisterGroup(number(in, 0, format))
	if err != nil {
		return refused(err)
	}
	said := make(chan []byte)
	go func() {
		defer close(said)
		if other, err := listener.Accept(); err == nil {
			defer func() { _ = other.Close() }()
			all, _ := io.ReadAll(other)
			said <- all
		}
	}()
	conn, err := group.Dial(hraft.ServerAddress(listener.Addr().String()), 10*time.Second)
	if err != nil {
		return refused(err)
	}
	_ = conn.Close()
	return ok(<-said)
}
