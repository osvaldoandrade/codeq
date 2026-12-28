package membership

import (
	"cmp"
	"slices"
	"strings"
)

// Led returns the numbers of the groups that the node leads.
func (n Node) Led() []int {
	var led []int
	for _, g := range n.Groups {
		if g.Leader == n.ID {
			led = append(led, g.Number)
		}
	}
	return led
}

// Heirs returns who could lead the groups of a node that stops, the best one first:
// the node that leads the first group, because the leaders of all groups belong
// together, then the one that could take the most of them, then the one that is closest
// to their leader. It leaves out who does not vote or does not answer.
//
// It is a guess from the last answers, and the handover of each group looks again.
// Successor is for a change that has written an entry and has seen who got it.
func (n Node) Heirs() []string {
	var heirs []heir
	for id := range n.Members() {
		if id == n.ID {
			continue
		}
		if h := n.heir(id); h.groups > 0 {
			heirs = append(heirs, h)
		}
	}
	slices.SortFunc(heirs, heir.compare)
	ids := make([]string, len(heirs))
	for i, h := range heirs {
		ids[i] = h.id
	}
	return ids
}

// heir is a node that could take groups over from one that stops.
type heir struct {
	id string
	// first says that it leads the first group already.
	first bool
	// groups is how many of the groups it could take, and lag how many entries it is
	// behind in all of them together.
	groups int
	lag    uint64
}

func (n Node) heir(id string) heir {
	h := heir{id: id, first: n.Groups[0].Leader == id}
	for _, g := range n.Groups {
		s, _ := g.Server(id)
		if g.Leader != n.ID || !s.Voter || !s.Answers {
			continue
		}
		h.groups++
		h.lag += g.LastIndex - min(s.LastLog, g.LastIndex)
	}
	return h
}

// compare puts the better heir first.
func (h heir) compare(other heir) int {
	if h.first != other.first {
		if h.first {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(other.groups, h.groups), cmp.Compare(h.lag, other.lag), strings.Compare(h.id, other.id))
}
