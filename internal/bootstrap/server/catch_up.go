package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
)

// replica is the store of one shard on this node.
type replica interface {
	// Behind returns how many entries of the log the store lacks.
	Behind() (uint64, error)
}

// catchUp knows whether the stores of this node have what the leaders have, but for
// the last entries (membership.MaxLag). Whoever stops the next node of a cluster
// waits until this one is ready. From then on a majority can need it, and writes
// would wait until it has everything.
//
// It asks for all shards at one look. Once that has gone well the node stays ready.
// If it falls behind later it still answers reads, and without it the other nodes
// would only have more to do. That is for an alert. There is no time limit either: a
// node that cannot keep up now would be let go with an even longer way to go.
type catchUp struct {
	replicas []replica // by shard
	done     atomic.Bool
}

func newCatchUp(nodes []*raftpkg.DB) *catchUp {
	c := &catchUp{}
	for _, node := range nodes {
		c.replicas = append(c.replicas, node)
	}
	return c
}

// check returns what this node lacks, or nil. While a snapshot replaces the state of a
// shard or the log is applied to it again, that counts at any time, because nobody can
// read the shard here then.
func (c *catchUp) check(context.Context) error {
	done := c.done.Load()
	var lacks []string
	for shard, r := range c.replicas {
		entries, err := r.Behind()
		unfinished := (*raftpkg.UnfinishedError)(nil)
		switch {
		case errors.As(err, &unfinished):
			lacks = append(lacks, fmt.Sprintf("shard %d: %s", shard, unfinished.Doing()))
		case done:
		case err != nil:
			lacks = append(lacks, fmt.Sprintf("shard %d: %v", shard, err))
		case entries > membership.MaxLag:
			lacks = append(lacks, fmt.Sprintf("shard %d: %d entries behind", shard, entries))
		}
	}
	if len(lacks) > 0 {
		return &behindError{lacks: lacks}
	}
	c.done.Store(true)
	return nil
}

// behindError says what this node lacks, by shard. The text is public
// (readiness.Check).
type behindError struct{ lacks []string }

func (e *behindError) Error() string { return strings.Join(e.lacks, ", ") }

const (
	// eventCatchingUp marks what the log says while this node catches up.
	eventCatchingUp = "codeq_catching_up"
	// catchUpInterval separates two lines about it.
	catchUpInterval = time.Minute
)

// watchCatchUp writes to the log what this node lacks, for as long as it does. The
// first line comes after an interval; most nodes are ready long before.
func (rt *pebbleRuntime) watchCatchUp() {
	if !rt.cfg.Raft.Enabled {
		return
	}
	l := &catchUpLog{logger: rt.logger}
	rt.background(func(ctx context.Context) (wait func()) {
		var looks sync.WaitGroup
		looks.Go(func() {
			runEvery(ctx, catchUpInterval, func() { l.look(rt.standing(), rt.catchUp.check(ctx)) })
		})
		return looks.Wait
	})
}

// catchUpLog remembers what the look before this one has seen.
type catchUpLog struct {
	logger *slog.Logger
	lacked bool
}

func (l *catchUpLog) look(standing membership.Standing, lacks error) {
	// Nobody sends the log to a node that is no member. standingLog is about that.
	if l.lacked && lacks != nil && (standing == membership.Voter || standing == membership.NonVoter) {
		l.logger.Warn("this node has not caught up with its cluster, and GET /readyz answers 503 until it has",
			"event", eventCatchingUp, "lacks", lacks)
	}
	l.lacked = lacks != nil
}
