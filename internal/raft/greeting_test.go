package raft

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// greetingNode is the end of the Raft connections of one node in a test of the
// greeting: its transport, what it has logged, and how many requests of other
// nodes it has been handed.
type greetingNode struct {
	trans    hraft.Transport
	address  hraft.ServerAddress
	log      *logged
	received atomic.Int64
}

// listenerKinds are the listeners that a group can have.
var listenerKinds = []struct {
	name   string
	shared bool
	tls    bool
}{
	{"a listener of its own", false, false},
	{"a listener of its own with TLS", false, true},
	{"a shared listener", true, false},
	{"a shared listener with TLS", true, true},
}

// baseLayer opens the listener of a group without the greeting.
func baseLayer(t *testing.T, shared bool, security *Security) hraft.StreamLayer {
	t.Helper()
	if !shared {
		layer, err := listen(Config{BindAddr: "127.0.0.1:0", Security: security})
		if err != nil {
			t.Fatal(err)
		}
		return layer
	}
	acceptor, err := NewMuxAcceptorAdvertising("127.0.0.1:0", "", security, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = acceptor.Close() })
	layer, err := acceptor.RegisterGroup(3)
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

// serve answers every request that a transport is handed, and counts them.
func (n *greetingNode) serve(t *testing.T, trans hraft.Transport) *greetingNode {
	t.Helper()
	n.trans, n.address = trans, trans.LocalAddr()
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		if closer, ok := trans.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	go func() {
		for {
			select {
			case rpc := <-trans.Consumer():
				n.received.Add(1)
				switch rpc.Command.(type) {
				case *hraft.AppendEntriesRequest:
					rpc.Respond(&hraft.AppendEntriesResponse{Success: true}, nil)
				case *hraft.RequestVoteRequest:
					rpc.Respond(&hraft.RequestVoteResponse{Granted: true}, nil)
				case *hraft.RequestPreVoteRequest:
					rpc.Respond(&hraft.RequestPreVoteResponse{Granted: true}, nil)
				case *hraft.TimeoutNowRequest:
					rpc.Respond(&hraft.TimeoutNowResponse{}, nil)
				case *hraft.InstallSnapshotRequest:
					_, _ = io.Copy(io.Discard, rpc.Reader)
					rpc.Respond(&hraft.InstallSnapshotResponse{Success: true}, nil)
				}
			case <-done:
				return
			}
		}
	}()
	return n
}

// greetingNodeOf opens the transport of a node with a data format, as a server
// does.
func greetingNodeOf(t *testing.T, shared bool, security *Security, format uint32) *greetingNode {
	t.Helper()
	n := &greetingNode{log: &logged{}}
	cfg := Config{SelfID: "node", DataFormat: format, Logger: n.log.logger(slog.LevelWarn)}
	return n.serve(t, transportOn(greeting(baseLayer(t, shared, security), cfg), cfg))
}

// refusals returns the lines in which the node says that it has refused a peer
// for its data format.
func (n *greetingNode) refusals() []string {
	var lines []string
	for _, line := range n.log.all() {
		if strings.Contains(line, "codeq_raft_data_format_refused") {
			lines = append(lines, line)
		}
	}
	return lines
}

// everyRequest sends one request of every kind that Raft has from one node to
// another, each on a connection of the kind that Raft uses for it, and returns
// what became of them by their names.
func everyRequest(from, to *greetingNode) map[string]error {
	const id = hraft.ServerID("other")
	entries := &hraft.AppendEntriesRequest{Term: 1, Entries: []*hraft.Log{{Index: 1, Term: 1, Type: hraft.LogCommand, Data: []byte("x")}}}
	results := map[string]error{
		"entries":     from.trans.AppendEntries(id, to.address, entries, &hraft.AppendEntriesResponse{}),
		"a heartbeat": from.trans.AppendEntries(id, to.address, &hraft.AppendEntriesRequest{Term: 1}, &hraft.AppendEntriesResponse{}),
		"a vote":      from.trans.RequestVote(id, to.address, &hraft.RequestVoteRequest{Term: 1}, &hraft.RequestVoteResponse{}),
		"an election": from.trans.TimeoutNow(id, to.address, &hraft.TimeoutNowRequest{}, &hraft.TimeoutNowResponse{}),
		"a snapshot": from.trans.InstallSnapshot(id, to.address, &hraft.InstallSnapshotRequest{Term: 1, Size: 4},
			&hraft.InstallSnapshotResponse{}, strings.NewReader("data")),
	}
	if asking, ok := from.trans.(hraft.WithPreVote); ok {
		results["a pre-vote"] = asking.RequestPreVote(id, to.address, &hraft.RequestPreVoteRequest{Term: 1}, &hraft.RequestPreVoteResponse{})
	}
	pipeline, err := from.trans.AppendEntriesPipeline(id, to.address)
	if err == nil {
		if _, err = pipeline.AppendEntries(entries, &hraft.AppendEntriesResponse{}); err == nil {
			select {
			case answered := <-pipeline.Consumer():
				err = answered.Error()
			case <-time.After(5 * time.Second):
				err = errors.New("no answer on the pipeline")
			}
		}
		_ = pipeline.Close()
	}
	results["entries in a row"] = err
	return results
}

// Two nodes with the same data format exchange every kind of request, on every
// kind of listener. Two with different ones exchange none: whoever dials is
// refused before it has sent a request, and whoever accepts hands none to Raft.
// Each of them says so once, with both numbers, however often it is tried.
func TestNodesOfDifferentDataFormatsExchangeNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range listenerKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			var security *Security
			if kind.tls {
				security = newSecurity(t, pki.NewCA(t, "cluster"), io.Discard)
			}
			ours, same, other := greetingNodeOf(t, kind.shared, security, 3), greetingNodeOf(t, kind.shared, security, 3), greetingNodeOf(t, kind.shared, security, 4)

			for request, err := range everyRequest(ours, same) {
				if err != nil {
					t.Errorf("%s to a node of the same data format: %v", request, err)
				}
			}
			if got := same.received.Load(); got != 7 {
				t.Errorf("a node of the same data format was handed %d requests, want 7", got)
			}

			for range 3 {
				for _, way := range [][2]*greetingNode{{ours, other}, {other, ours}} {
					from, to := way[0], way[1]
					for request, err := range everyRequest(from, to) {
						var refused *DataFormatError
						if !errors.As(err, &refused) || !refused.Said || refused.Ours+refused.Theirs != 7 {
							t.Errorf("%s between the data formats 3 and 4: %v, want a DataFormatError with both", request, err)
						}
					}
				}
			}
			if a, b := ours.received.Load(), other.received.Load(); a != 0 || b != 0 {
				t.Errorf("the nodes of different data formats were handed %d and %d requests of each other", a, b)
			}
			for n, numbers := range map[*greetingNode]string{ours: `"dataFormatVersion":3,"theirs":4`, other: `"dataFormatVersion":4,"theirs":3`} {
				// Once for the node that it dialed, as an error, and once for the node
				// that dialed it.
				lines := n.refusals()
				if len(lines) != 2 {
					t.Fatalf("a node logged %d refusals, want one for each direction:\n%s", len(lines), strings.Join(lines, "\n"))
				}
				slices.Sort(lines)
				for i, begins := range []string{`{"level":"ERROR","msg":"raft: no connection to a peer`, `{"level":"WARN","msg":"raft: closed the connection of a peer`} {
					if !strings.HasPrefix(lines[i], begins) || !strings.Contains(lines[i], numbers) {
						t.Errorf("a refusal reads %s, want %s… with %s", lines[i], begins, numbers)
					}
				}
			}
			if lines := same.refusals(); len(lines) != 0 {
				t.Errorf("a node of the same data format logged a refusal: %s", lines)
			}
		})
	}
}

// A build that knows no greeting says no data format. It is refused like a node
// of another one: its requests reach nobody, and it is handed none.
func TestANodeThatSaysNoDataFormatIsRefused(t *testing.T) {
	t.Parallel()
	for _, kind := range listenerKinds {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			var security *Security
			if kind.tls {
				security = newSecurity(t, pki.NewCA(t, "cluster"), io.Discard)
			}
			ours := greetingNodeOf(t, kind.shared, security, 3)
			silent := (&greetingNode{log: &logged{}}).serve(t, hraft.NewNetworkTransport(baseLayer(t, kind.shared, security), 0, time.Second, io.Discard))

			for request, err := range everyRequest(ours, silent) {
				var refused *DataFormatError
				if !errors.As(err, &refused) || refused.Said || refused.Ours != 3 {
					t.Errorf("%s to a node that says no data format: %v, want a DataFormatError without theirs", request, err)
				}
			}
			for request, err := range everyRequest(silent, ours) {
				if err == nil {
					t.Errorf("%s of a node that says no data format was answered", request)
				}
			}
			if a, b := ours.received.Load(), silent.received.Load(); a != 0 || b != 0 {
				t.Errorf("the two nodes were handed %d and %d requests of each other", a, b)
			}
			lines := ours.refusals()
			if len(lines) != 2 {
				t.Fatalf("the node logged %d refusals, want one for each direction:\n%s", len(lines), strings.Join(lines, "\n"))
			}
			for _, line := range lines {
				if !strings.Contains(line, "did not say its data format") || !strings.Contains(line, `"dataFormatVersion":3`) {
					t.Errorf("the refusal does not say what is missing: %s", line)
				}
			}
		})
	}
}

// The groups of a node share what they remember, so its log names a peer once
// and not once for each group.
func TestTheGroupsOfANodeNameAPeerOfAnotherDataFormatOnce(t *testing.T) {
	t.Parallel()
	node := func(format uint32) (*logged, []*greetingNode) {
		acceptor, err := NewMuxAcceptor("127.0.0.1:0", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = acceptor.Close() })
		log, refused := &logged{}, &RefusedPeers{}
		groups := make([]*greetingNode, 3)
		for i := range groups {
			layer, err := acceptor.RegisterGroup(uint32(i))
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{SelfID: "node", DataFormat: format, Refused: refused, Logger: log.logger(slog.LevelWarn)}
			groups[i] = (&greetingNode{log: log}).serve(t, transportOn(greeting(layer, cfg), cfg))
		}
		return log, groups
	}
	_, ours := node(3)
	_, theirs := node(4)
	for i, group := range ours {
		for range 2 {
			err := group.trans.RequestVote("other", theirs[i].address, &hraft.RequestVoteRequest{Term: 1}, &hraft.RequestVoteResponse{})
			if refused := (*DataFormatError)(nil); !errors.As(err, &refused) {
				t.Errorf("a vote of group %d: %v, want a DataFormatError", i, err)
			}
		}
	}
	for name, n := range map[string]*greetingNode{"the node that dialed": ours[0], "the node that was dialed": theirs[0]} {
		if lines := n.refusals(); len(lines) != 1 {
			t.Errorf("%s logged %d refusals for one peer in three groups, want one:\n%s", name, len(lines), strings.Join(lines, "\n"))
		}
	}
}

// The library logs every request to a peer that fails, with the error. For a
// peer of another data format the greeting has logged the reason once, so those
// lines are left out, and the others stay.
func TestTheLibraryDoesNotRepeatARefusedDataFormat(t *testing.T) {
	var out logged
	raft := raftLogger(out.logger(slog.LevelDebug))
	refusal := &DataFormatError{Peer: "10.0.0.2:7000", Ours: 3, Theirs: 4, Said: true}
	raft.Error("failed to heartbeat to", "peer", "10.0.0.2:7000", "backoff time", time.Second, "error", refusal)
	raft.Error("failed to appendEntries to", "peer", "10.0.0.2:7000", "error", fmt.Errorf("dial: %w", refusal))
	raft.Error("failed to make requestVote RPC", "target", "10.0.0.2:7000", "error", refusal, "term", 7)
	raft.Error("failed to heartbeat to", "peer", "10.0.0.3:7000", "error", io.ErrUnexpectedEOF)
	want := `{"level":"ERROR","msg":"raft: failed to heartbeat to","shard":3,"peer":"10.0.0.3:7000","error":"unexpected EOF"}`
	if got := strings.Join(out.all(), "\n"); got != want {
		t.Errorf("logged:\n%s\nwant:\n%s", got, want)
	}
}

// A node that is not admitted yet hangs up on the others, as before. It says its
// data format first, so a node of the same one is not told that it has reached
// another build.
func TestANodeThatWaitsSaysItsDataFormatBeforeItHangsUp(t *testing.T) {
	t.Parallel()
	waiting := &DB{cfg: Config{BindAddr: "127.0.0.1:0", Waiting: true}}
	trans, err := openHearing(waiting.cfg, &waiting.hearing, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = trans.Close() }()
	ours := greetingNodeOf(t, false, nil, 0)
	err = ours.trans.RequestVote("waiting", trans.LocalAddr(), &hraft.RequestVoteRequest{Term: 1}, &hraft.RequestVoteResponse{})
	if refused := (*DataFormatError)(nil); err == nil || errors.As(err, &refused) {
		t.Errorf("a request to a node that waits: %v, want that the connection ends after the greeting", err)
	}
	if lines := ours.refusals(); len(lines) != 0 {
		t.Errorf("the node logged that the one that waits has another data format: %s", lines)
	}
}
