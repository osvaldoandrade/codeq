package membership

import (
	"slices"
	"time"
)

const (
	// GatherAfter is how long the first group and another one have to keep
	// their leaders before a node hands the other one over. An election that
	// has just ended can be followed by the next, and a node that stops needs a
	// moment to hand all of its groups over. Nobody can publish to a topic
	// until one node leads all groups, so the wait is short.
	GatherAfter = 3 * time.Second
	// firstSetback is by how much the first setback makes that wait longer.
	firstSetback = 8
	// gatherAtLatest is as far as the wait grows.
	gatherAtLatest = 10 * time.Minute
	// setbackCounts is how long a setback makes the wait longer.
	setbackCounts = time.Hour
)

// Leadership is who leads a group as one node sees it. Leader is empty while the
// node knows of nobody.
type Leadership struct {
	Leader string
	Term   uint64
}

// Gathering tells a node when to hand over a group that it leads, so that the
// leader of the first group leads them all. A claim only finds the tasks of the
// groups that its node leads.
//
// Every node decides for the groups that it leads, from what Raft tells it. No
// node is preferred: the leader of the first group is whoever that group has
// elected. So a node that comes back takes nothing back, and a group moves once
// for each change of that leader.
//
// A move does harm when it fails, because the group takes no writes meanwhile, and
// when the new leader loses the group again. After such a setback the wait before
// the group moves to the same node another time is firstSetback times as long, and
// each further one doubles it. The nodes that only watch see that a group is lost
// and count it too, so the wait holds for whoever leads the group next.
//
// A Gathering is not safe for concurrent use.
type Gathering struct {
	self   string
	after  time.Duration
	groups []gathered
}

// gathered is what a node remembers about a group.
type gathered struct {
	Leadership
	// since is when the node first saw this leadership, and tried when it last
	// tried to hand the group over.
	since, tried time.Time
	// last is the last node known to lead the group.
	last     string
	setbacks []setback
}

// setback is a move to a node that did not last.
type setback struct {
	node string
	at   time.Time
}

// NewGathering returns the Gathering of a node. after is GatherAfter, or less in a
// test.
func NewGathering(self string, after time.Duration) *Gathering {
	return &Gathering{self: self, after: after}
}

// See takes in who leads each group now.
func (g *Gathering) See(now time.Time, groups []Leadership) {
	if len(g.groups) != len(groups) {
		g.groups = make([]gathered, len(groups))
	}
	for i, seen := range groups {
		known := &g.groups[i]
		if known.Leadership == seen {
			continue
		}
		known.Leadership, known.since = seen, now
		if i == 0 {
			// Who has lost the first group as well has failed as a node. That
			// says nothing about a group it was handed.
			g.forgive(now.Add(-g.after))
		}
		if seen.Leader == "" || seen.Leader == known.last {
			continue
		}
		if i > 0 && known.last != "" && known.last == g.groups[0].Leader {
			known.setBack(known.last, now)
		}
		known.last = seen.Leader
	}
}

// forgive forgets the setbacks after a time.
func (g *Gathering) forgive(after time.Time) {
	for i := range g.groups {
		known := &g.groups[i]
		known.setbacks = slices.DeleteFunc(known.setbacks, func(s setback) bool { return s.at.After(after) })
	}
}

// setBack notes that a move to a node did not last, and drops what is too long ago
// to count.
func (k *gathered) setBack(node string, now time.Time) {
	k.setbacks = append(slices.DeleteFunc(k.setbacks, func(s setback) bool { return !s.counts(now) }), setback{node, now})
}

func (s setback) counts(now time.Time) bool { return now.Sub(s.at) < setbackCounts }

// Next returns a group to hand over now, and to whom. The caller says with Tried
// what became of it.
func (g *Gathering) Next(now time.Time) (group int, to string, due bool) {
	if len(g.groups) == 0 {
		return 0, "", false
	}
	first := g.groups[0]
	if first.Leader == "" || first.Leader == g.self {
		return 0, "", false
	}
	for i, known := range g.groups {
		if known.Leader != g.self {
			continue
		}
		steady := now.Sub(latest(first.since, known.since, known.tried))
		if steady >= g.wait(known, first.Leader, now) {
			return i, first.Leader, true
		}
	}
	return 0, "", false
}

// Tried notes a try to hand a group over. failed says that the group had to stop
// its writes for it and that the node did not take over. A node that could not take
// over, which nobody tried to make the leader, has not failed: the group may move
// as soon as it can.
func (g *Gathering) Tried(now time.Time, group int, to string, failed bool) {
	known := &g.groups[group]
	known.tried = now
	if failed {
		known.setBack(to, now)
	}
}

// wait returns how long the leaders have to stay as they are before the group moves
// to a node.
func (g *Gathering) wait(known gathered, to string, now time.Time) time.Duration {
	wait, longer := g.after, time.Duration(firstSetback)
	for _, s := range known.setbacks {
		if s.node == to && s.counts(now) {
			wait, longer = min(longer*wait, gatherAtLatest), 2
		}
	}
	return wait
}

func latest(times ...time.Time) time.Time {
	var last time.Time
	for _, t := range times {
		if t.After(last) {
			last = t
		}
	}
	return last
}
