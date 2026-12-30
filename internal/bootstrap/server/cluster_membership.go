package server

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// What a node is in its cluster decides what it answers (ADR 0023). A node that
// waits to be added has an empty store, and one that was removed has the store
// of the day it left. Neither knows it from the requests it gets, so every
// route and stream that reads or writes tasks asks here first.

// standing returns what this node is in its cluster. A node without Raft is
// the only member of its own.
func (rt *pebbleRuntime) standing() membership.Standing {
	if !rt.cfg.Raft.Enabled {
		return membership.Voter
	}
	groups := make([]membership.Standing, 0, len(rt.raftNodes))
	for _, node := range rt.raftNodes {
		groups = append(groups, node.Standing())
		if groups[len(groups)-1] == membership.Voter {
			break // InCluster decides by it, whatever the others are
		}
	}
	return membership.InCluster(groups, rt.joining.Load())
}

// checkServing returns why this node must not serve requests, or nil.
func (rt *pebbleRuntime) checkServing() error {
	if err := rt.member.checkTogether(); err != nil {
		return err
	}
	return rt.checkMember()
}

// checkMember returns why this node is no full member of its cluster, or nil.
func (rt *pebbleRuntime) checkMember() error {
	if asking := rt.asking.Load(); asking != nil {
		return asking
	}
	return membership.CheckServing(rt.standing())
}

// requireMember answers 503 while the node must not serve requests. It closes the
// connection with that, because a load balancer leads the next one to another node. A
// client that keeps its connection would be refused for as long as this node runs.
func requireMember(check func() error) gin.HandlerFunc {
	return func(c *gin.Context) {
		if check == nil { // an Application assembled by hand
			return
		}
		if err := check(); err != nil {
			c.Header("Connection", "close")
			apierror.Write(c, err)
		}
	}
}

// membersOnly refuses a stream while the node must not serve requests. The
// client connects again, to another node when it knows one. The health and the
// reflection of gRPC are about the node and not about tasks, so they go through.
func membersOnly(check func() error) grpc.ServerOption {
	return grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := check(); err != nil && !strings.HasPrefix(info.FullMethod, "/grpc.") {
			return status.Error(codes.Unavailable, err.Error())
		}
		return handler(srv, stream)
	})
}

// eventMemberStanding marks what the log says about this node as a member.
const eventMemberStanding = "codeq_member_standing"

// standingInterval separates two looks of the standing log.
const standingInterval = time.Second

// watchStanding writes to the log what this node is in its cluster, when that
// is anything but a full member and when it changes, and ends the streams of a node
// that was removed.
func (rt *pebbleRuntime) watchStanding(streams ...*grpcServerHandle) {
	if !rt.cfg.Raft.Enabled {
		return
	}
	l := &standingLog{logger: rt.logger, addCommand: rt.addCommand(), said: membership.Voter, before: rt.standing()}
	rt.background(func(ctx context.Context) (wait func()) {
		var looks sync.WaitGroup
		looks.Go(func() {
			runEvery(ctx, standingInterval, func() {
				// findOut writes about the standing while it asks.
				if rt.asking.Load() == nil && l.look(rt.standing()) {
					rt.endStreamsOfARemovedNode(l.said, streams)
				}
			})
		})
		return looks.Wait
	})
}

// endStreamsOfARemovedNode sends the clients on the streams away from a node that has no
// tasks for them any more. When the node is a member again, new streams may stay.
func (rt *pebbleRuntime) endStreamsOfARemovedNode(now membership.Standing, streams []*grpcServerHandle) {
	for _, handle := range streams {
		switch {
		case handle == nil:
		case now == membership.Removed:
			handle.notice.Give(deadlinesOf(time.Now(), rt.cfg.Shutdown.GracePeriod()).workers)
		case now == membership.Voter:
			handle.notice.Renew()
		}
	}
}

// addCommand is what an operator runs to add this node to a cluster.
func (rt *pebbleRuntime) addCommand() string {
	const unknown = "<HTTP base URL of this node>"
	httpAddr := rt.cfg.Raft.PeerHTTPAddrs[rt.cfg.Raft.SelfID]
	if httpAddr == "" {
		httpAddr = unknown
	}
	return fmt.Sprintf("codeq cluster add %s --raft-addr %s --http-addr %s", rt.cfg.Raft.SelfID, rt.raftNodes[0].AdvertiseAddr(), httpAddr)
}

// standingLog remembers what the log says already.
type standingLog struct {
	logger     *slog.Logger
	addCommand string
	// said is the last thing written, and before what the last look saw. A
	// node that is just being added is Removed for a moment, when it gets a
	// snapshot that is older than its own membership, so only what two looks
	// have seen is written.
	said, before membership.Standing
}

// look returns true when the node has become something else, which said has then.
func (l *standingLog) look(now membership.Standing) (changed bool) {
	settled := now == l.before
	l.before = now
	if !settled || now == l.said {
		return false
	}
	l.said = now
	attrs := []any{"event", eventMemberStanding, "standing", now}
	switch now {
	case membership.Voter:
		l.logger.Info("this node is a member of the cluster now", attrs...)
	case membership.NonVoter:
		l.logger.Info("this node has no vote in its cluster and serves no requests: it is being added or removed", attrs...)
	case membership.NotAdded:
		l.logger.Info("this node belongs to no cluster and serves no requests until an operator adds it, and removes it before that if it was a member",
			append(attrs, "add", l.addCommand)...)
	case membership.NotContacted:
		l.logger.Info("this node belongs to no cluster yet and serves no requests: the node that forms the cluster has to contact it; "+
			"to add it to one that is there already, start it with raft.join and an empty data directory", attrs...)
	case membership.Removed:
		l.logger.Warn("this node is not a member of its cluster and serves no requests: it was removed; add it again, or stop it and delete its data directory",
			append(attrs, "add", l.addCommand)...)
	}
	return true
}

// warnPeersDiffer tells the operator that raft.peers is not what the cluster
// runs with. It is read once, when a cluster is formed; from then on the
// members change through the administrative routes.
func (rt *pebbleRuntime) warnPeersDiffer() {
	members, err := rt.raftNodes[0].Configuration()
	if err != nil || len(members) == 0 {
		return
	}
	if differences := peerDifferences(rt.cfg.Raft.Peers, members); len(differences) > 0 {
		rt.logger.Warn("raft.peers is not the list of the members of the cluster; it is only read when a cluster is formed, and the members Raft has stored count",
			"differences", differences)
	}
}

// peerDifferences compares raft.peers with the members Raft has stored. A node
// that only names itself says nothing about the others.
func peerDifferences(peers map[string]string, members []raftpkg.Member) []string {
	var differences []string
	stored := make(map[string]string, len(members))
	for _, m := range members {
		stored[m.ID] = m.Addr
	}
	for _, id := range slices.Sorted(maps.Keys(peers)) {
		switch addr, member := stored[id]; {
		case !member:
			differences = append(differences, id+" is not a member")
		case !strings.EqualFold(addr, peers[id]):
			differences = append(differences, fmt.Sprintf("%s is a member with the address %s, not %s", id, addr, peers[id]))
		}
	}
	if len(peers) < 2 {
		return differences
	}
	for _, m := range members {
		if _, named := peers[m.ID]; !named {
			differences = append(differences, m.ID+" is a member and not in raft.peers")
		}
	}
	return differences
}

// muxAdvertiseAddr is the address this node announces to the others.
// hashicorp/raft records and compares votes by the candidate's advertised
// address, so voters that all advertised the shared wildcard listener
// ("[::]:7000") looked like one candidate and one term could elect two
// leaders. Each node advertises its own entry in raft.peers, which
// Config.Validate guarantees to be distinct and dialable when there are
// several. A node without an entry of its own, or with one that nobody could
// dial, keeps the address of its listener: that is a cluster of one, which
// cannot grow until the entry is set.
func muxAdvertiseAddr(cfg *config.Config) string {
	own := cfg.Raft.Peers[cfg.Raft.SelfID]
	if len(cfg.Raft.Peers) < 2 && !membership.Dialable(own) {
		return ""
	}
	return own
}

// checkJoin decides from what the members of raft.join say whether this build
// can run in their cluster: it has to read and write their data format. A node
// that is refused here would be refused when it is added; it is told now,
// before it waits for that.
func (rt *pebbleRuntime) checkJoin(members map[string]clusterid.Report) error {
	answered := false
	for _, member := range slices.Sorted(maps.Keys(members)) {
		if members[member].ClusterID == "" {
			continue // a node that waits itself
		}
		answered = true
		if theirs := members[member].DataFormat; theirs != datadir.FormatVersion {
			return fmt.Errorf("this node cannot join the cluster of %s: %w", member, &membership.FormatError{Theirs: theirs, Ours: datadir.FormatVersion})
		}
	}
	if !answered {
		rt.logger.Warn("no member of raft.join has answered; this node waits to be added all the same", "join", len(rt.cfg.Raft.Join))
	}
	return nil
}
