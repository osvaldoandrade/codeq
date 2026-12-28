package server

import (
	"context"
	"errors"
	"strconv"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
)

// handover gives the shards that this node leads to another one.
func (rt *pebbleRuntime) handover() membersapp.Handover {
	return membersapp.Handover{Groups: shardGroups{rt: rt}, Ready: rt.peerReady, Count: countHandover, Logger: rt.logger}
}

func countHandover(shard int, reason, outcome string) {
	metrics.RaftHandovers.WithLabelValues(strconv.Itoa(shard), reason, outcome).Inc()
}

// startHandoverSeries has the metric begin at 0 for a reason, because Prometheus sees
// no increase in a series that begins with 1.
func (rt *pebbleRuntime) startHandoverSeries(reason string) {
	for shard := range rt.raftNodes {
		for _, outcome := range []string{membersapp.HandedOver, membersapp.HandoverFailed, membersapp.HandoverWaits} {
			metrics.RaftHandovers.WithLabelValues(strconv.Itoa(shard), reason, outcome)
		}
	}
}

// peerReady returns why another node takes no requests now. A cluster can do without
// the HTTP addresses of its nodes. Nobody can ask such a node, and what Raft says
// about it has to do.
func (rt *pebbleRuntime) peerReady(ctx context.Context, node string) error {
	err := rt.peers.Ready(ctx, node)
	var unknown *peerversion.NoAddressError
	if errors.As(err, &unknown) {
		return nil
	}
	return err
}
