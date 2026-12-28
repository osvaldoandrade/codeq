package membership

import (
	"context"
	"errors"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

const (
	// lookInterval separates two looks at who leads the groups.
	lookInterval = time.Second
	// handoverTimeout bounds a handover. It is an entry that a quorum confirms, the
	// answer of the other node, and a leadership that arrives there within an
	// election timeout.
	handoverTimeout = 10 * time.Second

	eventHandoverWaits = "codeq_shard_handover_waits"
)

// LeadersApart is the reason of a handover: the groups have leaders on different
// nodes, and a claim only finds the tasks of the groups that its node leads.
const LeadersApart = "leaders_apart"

// Gatherer hands the groups that this node leads to the leader of the first one, so
// that one node leads them all. core.Gathering decides when.
type Gatherer struct {
	handover Handover
	// leadership returns who leads a group as far as this node knows.
	leadership func(group int) core.Leadership
	gathering  *core.Gathering
	// waits has the node that could not take a group over, once the log says so.
	waits map[int]string
}

// NewGatherer returns the Gatherer of a node. after is core.GatherAfter, or less in a
// test.
func NewGatherer(handover Handover, leadership func(group int) core.Leadership, after time.Duration) *Gatherer {
	return &Gatherer{
		handover: handover, leadership: leadership,
		gathering: core.NewGathering(handover.Groups.Self(), after), waits: map[int]string{},
	}
}

// Run looks at the leaders until ctx ends, and hands over what is due, one group
// after the other.
func (g *Gatherer) Run(ctx context.Context) {
	ticker := time.NewTicker(lookInterval)
	defer ticker.Stop()
	for {
		g.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g *Gatherer) round(ctx context.Context) {
	for ctx.Err() == nil {
		seen := make([]core.Leadership, g.handover.Groups.Count())
		for i := range seen {
			seen[i] = g.leadership(i)
		}
		g.gathering.See(time.Now(), seen)
		group, to, due := g.gathering.Next(time.Now())
		if !due {
			return
		}
		g.hand(ctx, group, to)
	}
}

// hand gives one group to the leader of the first.
func (g *Gatherer) hand(ctx context.Context, group int, to string) {
	within, cancel := context.WithTimeout(ctx, handoverTimeout)
	defer cancel()
	err := g.handover.Give(within, group, to, LeadersApart)
	if err != nil && ctx.Err() != nil {
		return // this node stops, and its groups elect their leaders
	}
	var unfit *UnfitError
	waits := errors.As(err, &unfit)
	g.gathering.Tried(time.Now(), group, to, err != nil && !waits)
	switch {
	case !waits:
		delete(g.waits, group)
	case g.waits[group] != to:
		// The next looks find the same, so the log has it once.
		g.waits[group] = to
		g.handover.Logger.WarnContext(ctx, "a shard stays, because the node that leads the first one cannot take it now",
			"event", eventHandoverWaits, "shard", group, "to", to, "reason", LeadersApart, "err", err)
	}
}
