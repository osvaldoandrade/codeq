package raft

import (
	"errors"
	"net"

	hraft "github.com/hashicorp/raft"
)

// electionTransport sends the requests of an election over connections of their
// own, one for each request.
//
// The transport of hashicorp/raft keeps connections to a member open, and learns
// that one has ended when the next request over it fails. After a restart of the
// member that is so for all of them. Raft sends heartbeats, entries and snapshots
// again, but it asks a member for its vote once, and a request that fails is a vote
// less. A node with connections to both other members of its group from before they
// restarted got no vote, and the group had no leader until the next election.
type electionTransport struct {
	networkTransport
	// elections keeps no connection, and accepts none.
	elections *hraft.NetworkTransport
}

var _ networkTransport = electionTransport{}

func newElectionTransport(conf hraft.NetworkTransportConfig) electionTransport {
	t := electionTransport{networkTransport: hraft.NewNetworkTransportWithConfig(&conf)}
	conf.Stream, conf.MaxPool = dialingLayer{StreamLayer: conf.Stream, closed: make(chan struct{})}, 0
	t.elections = hraft.NewNetworkTransportWithConfig(&conf)
	return t
}

// RequestPreVote asks a member whether it would vote for this node.
func (t electionTransport) RequestPreVote(id hraft.ServerID, target hraft.ServerAddress, args *hraft.RequestPreVoteRequest, resp *hraft.RequestPreVoteResponse) error {
	return t.elections.RequestPreVote(id, target, args, resp)
}

// RequestVote asks a member for its vote.
func (t electionTransport) RequestVote(id hraft.ServerID, target hraft.ServerAddress, args *hraft.RequestVoteRequest, resp *hraft.RequestVoteResponse) error {
	return t.elections.RequestVote(id, target, args, resp)
}

// TimeoutNow asks a member to hold an election at once.
func (t electionTransport) TimeoutNow(id hraft.ServerID, target hraft.ServerAddress, args *hraft.TimeoutNowRequest, resp *hraft.TimeoutNowResponse) error {
	return t.elections.TimeoutNow(id, target, args, resp)
}

// Close ends both transports.
func (t electionTransport) Close() error {
	return errors.Join(t.networkTransport.Close(), t.elections.Close())
}

// dialingLayer is a StreamLayer for a transport that only sends. Whoever has the
// one inside accepts its connections, and closes it.
type dialingLayer struct {
	hraft.StreamLayer
	closed chan struct{}
}

// Accept returns when the layer is closed, without a connection.
func (l dialingLayer) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

// Close ends Accept. The transport calls it once.
func (l dialingLayer) Close() error {
	close(l.closed)
	return nil
}
