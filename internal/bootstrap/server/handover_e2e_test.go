package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// giveAway hands every shard of a node over at the same time, as a node that stops
// does, and returns what became of each. It tries again while the other node cannot
// take a shard: on a busy machine one that is well can be too slow for a moment.
func (c *fwdCluster) giveAway(from, to int, within time.Duration) []error {
	c.t.Helper()
	groups := c.nodes[from].app.Members.(*membersapp.Service).Groups.(shardGroups)
	ctx, cancel := context.WithTimeout(c.t.Context(), within)
	defer cancel()
	failed := make([]error, groups.Count())
	var gives sync.WaitGroup
	for shard := range failed {
		gives.Go(func() {
			wait.Poll(within, func() bool {
				failed[shard] = groups.rt.handover().Give(ctx, shard, c.nodes[to].id, "for_a_test")
				var unfit *membersapp.UnfitError
				return !errors.As(failed[shard], &unfit)
			})
		})
	}
	gives.Wait()
	return failed
}

// handovers returns how many handovers of any shard had an outcome.
func handovers(t *testing.T, outcome string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != "codeq_raft_handovers_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			if labelValue(m.GetLabel(), "outcome") == outcome {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

func TestANodeHandsAllItsShardsOverAtOnce(t *testing.T) {
	const shards = 4
	c := startForwardCluster(t, fwdOptions{shards: shards, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(20 * time.Second)
	next := c.others(leader)[0]
	before := handovers(t, membersapp.HandedOver)
	if err := errors.Join(c.giveAway(leader, next, 10*time.Second)...); err != nil {
		t.Fatal(err)
	}
	if got := c.waitLeaderOfAll(20 * time.Second); got != next {
		t.Fatalf("%s leads every shard, want %s", c.nodes[got].id, c.nodes[next].id)
	}
	if n := handovers(t, membersapp.HandedOver) - before; n != shards {
		t.Errorf("the metric has counted %v handovers, want %d", n, shards)
	}
}

// Without a quorum no entry is confirmed and no node takes a shard. Whoever hands
// them over is told so when its time is over, and nothing was tried.
func TestAHandoverDoesNotWaitForAQuorum(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 2, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(20 * time.Second)
	others := c.others(leader)
	for _, node := range others {
		c.nodes[node].stop()
	}
	const within = 2 * time.Second
	began := time.Now()
	for shard, err := range c.giveAway(leader, others[0], within) {
		var unfit *membersapp.UnfitError
		if !errors.As(err, &unfit) {
			t.Errorf("shard %d: %v, want an UnfitError", shard, err)
		}
	}
	if took := time.Since(began); took > within+time.Second {
		t.Errorf("it took %s", took)
	}
}
