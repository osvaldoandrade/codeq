//go:build chaos && unix

package chaos

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// The cluster changes its members through the routes an operator uses, and with
// what an operator knows: a change that did not finish is asked for again.

const (
	pathMembers = "/v1/codeq/admin/cluster/members"
	// changeTimeout bounds a change of the members, however often it is asked
	// for. It outlasts every cut of a scenario.
	changeTimeout = 60 * time.Second
	// stepTimeout bounds one request for it. The server gives an add that does
	// not get on five seconds, and a node that is cut off answers no sooner
	// than its last write has failed.
	stepTimeout = 12 * time.Second
)

// changeMembers asks the given nodes in turn for a change of the members until
// one of them says that it is made. That the quorum is at risk is no final answer:
// the leader gives the voters one second to confirm an entry, and on a busy machine
// one that is well can take longer.
func (a *api) changeMembers(through []string, method, path string, body any) error {
	return a.askForMembers(through, method, path, body, false)
}

// askForMembers is changeMembers. With atRiskIsFinal, an answer that the quorum is
// at risk is a refusal like any other: the caller knows of a voter that cannot answer.
func (a *api) askForMembers(through []string, method, path string, body any, atRiskIsFinal bool) error {
	deadline := time.Now().Add(changeTimeout)
	for n := 0; ; n++ {
		id := through[n%len(through)]
		a.env.throttle()
		got := a.send(id, method, path, producerToken, body, stepTimeout)
		switch {
		case got.outcome() == Ack:
			return nil
		case got.outcome() == Rejected && (atRiskIsFinal || got.reason() != quorumAtRisk):
			return &refusedChange{fmt.Sprintf("%s refuses %s %s: %d %s", id, method, path, got.status, got.body)}
		case time.Now().After(deadline):
			return fmt.Errorf("%s %s was not done within %s; the last answer, of %s: %d %s %s", method, path, changeTimeout, id, got.status, got.reason(), got.body)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// refusedChange is a change of the members that the cluster does not make.
type refusedChange struct{ reason string }

func (e *refusedChange) Error() string { return e.reason }

// RemoveMember takes a node out of the cluster, asking the given others.
func (a *api) RemoveMember(id string, through []string) error {
	return a.changeMembers(through, http.MethodDelete, pathMembers+"/"+url.PathEscape(id), nil)
}

// RemoveNeededMember asks the given nodes to take a node out of a cluster that cannot
// spare it, because another voter is out of reach. What the cluster says then is that
// the quorum is at risk, and here that is its answer: asking again would get the same.
func (a *api) RemoveNeededMember(id string, through []string) error {
	return a.askForMembers(through, http.MethodDelete, pathMembers+"/"+url.PathEscape(id), nil, true)
}

// AddMember makes a node a member of the cluster, asking the given others. Each of
// them has settings of its own here, in which the others are behind its proxies. The
// leader refuses an HTTP address that is not the one in its settings, so it gets that
// one, and another leader gets another one.
//
// A request whose answer was lost may have been carried out all the same, and then
// the node that was added can be the one that leads. Only a voter is elected, so the
// add is done: nobody is left to ask, and the node would refuse the address that
// another leader has for it.
func (a *api) AddMember(id string, through []string) error {
	voters := append(slices.Clone(through), id)
	for deadline := time.Now().Add(changeTimeout); ; {
		leader, err := a.cluster.WaitLeaderAmong(voters, time.Until(deadline))
		if err != nil || leader == id {
			return err
		}
		member := membership.Member{ID: id, RaftAddr: a.cluster.nodes[id].raftAddr, HTTPAddr: "http://" + a.cluster.http[link{leader, id}].Addr()}
		err = a.changeMembers(through, http.MethodPost, pathMembers+"?timeoutSeconds=5", member)
		if refused := (*refusedChange)(nil); !errors.As(err, &refused) || slices.Equal(a.cluster.leaders(voters), []string{leader}) {
			return err
		}
	}
}

// Suffrages returns what each member of the cluster is, as the leader knows it.
func (a *api) Suffrages(through string) (map[string]string, error) {
	got := a.fetch(through, pathMembers)
	if got.outcome() != Ack {
		return nil, fmt.Errorf("%s does not tell the members: %d %s", through, got.status, got.reason())
	}
	var overview membership.Overview
	if err := json.Unmarshal(got.body, &overview); err != nil {
		return nil, err
	}
	is := map[string]string{}
	for _, g := range overview.Groups {
		for _, m := range g.Members {
			is[m.ID] = string(m.Suffrage)
		}
	}
	for _, m := range overview.Leftover {
		is[m.ID] = "left over"
	}
	return is, nil
}

// joins has the settings of a machine that replaces a node: it joins the cluster
// of the others.
func (c *Cluster) joins(id string) []string {
	var members []string
	for _, other := range c.Others(id) {
		members = append(members, "http://"+c.http[link{id, other}].Addr())
	}
	return []string{"RAFT_BOOTSTRAP=false", "RAFT_JOIN=" + strings.Join(members, ",")}
}

// StartEmpty starts a node that is down with nothing on its disk, and returns once
// it waits to be added. env changes its settings. Without any it has those of its
// first day, and has to find out itself that its cluster was formed long ago.
func (c *Cluster) StartEmpty(id string, env ...string) error {
	n := c.nodes[id]
	n.mark("start with an empty data directory")
	data := n.data()
	if err := errors.Join(os.RemoveAll(data), os.MkdirAll(data, 0o755)); err != nil {
		return err
	}
	n.env = append(n.env, env...)
	return c.StartOutside(id)
}

// StartOutside starts a node that is down, and returns once it waits to be added.
func (c *Cluster) StartOutside(id string) error {
	n := c.nodes[id]
	if err := n.start(); err != nil {
		return err
	}
	deadline := time.Now().Add(startTimeout)
	for {
		var got answer
		got.status, got.body, got.err = c.get(id, "/v1/codeq/raft/status", producerToken, time.Second)
		if got.outcome() == Ack && strings.Contains(string(got.body), `"standing":"`+string(membership.NotAdded)+`"`) {
			return nil
		}
		if err := n.crashed(); err != nil {
			return fmt.Errorf("%w\n%s", err, c.LogTail(id, 40))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s does not wait to be added %s after its start: %s %s\n%s", id, startTimeout, got.body, got.reason(), c.LogTail(id, 40))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// removeBehindItsBack takes a node out of the cluster while it is cut off, and
// connects it again. The node does not know what happened and goes on as a
// member: it asks for votes, and serves what it holds.
func (s *scenario) removeBehindItsBack(node string, rest []string) bool {
	target := node + " | " + strings.Join(rest, ",")
	if !s.inject("partition", target, true, func() error {
		s.cluster.Partition([]string{node}, rest)
		_, err := s.cluster.WaitLeaderAmong(rest, s.electionBound())
		return err
	}) || !s.settle("partition "+target) {
		return false
	}
	if !s.inject("remove", node, true, func() error { return s.api.RemoveMember(node, rest) }) || !s.settle("remove "+node) {
		return false
	}
	s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal "+target) {
		return false
	}
	s.dwell(1*time.Second, 2*time.Second)
	if len(s.cluster.leaders([]string{node})) > 0 {
		s.problem("%s leads although it was removed", node)
		return false
	}
	return true
}

// replaceDuringACut starts a removed node again with an empty disk and adds it,
// while a link between two of the three is cut for a time.
func (s *scenario) replaceDuringACut(round int, node string, rest []string) bool {
	if !s.inject("kill", node, true, func() error { return s.cluster.Kill(node) }) {
		return false
	}
	finished := s.finishedSoFar()
	if !s.inject("start-empty", node, true, func() error { return s.cluster.StartEmpty(node, s.cluster.joins(node)...) }) || !s.settle("start-empty "+node) {
		return false
	}
	leader := s.leader()
	if leader == "" {
		return false
	}
	follower := s.cluster.Others(node, leader)[0]
	cut, from, progress := cutDuringAnAdd(round, node, leader, follower)
	target := strings.Join(cut, ",") + " | " + strings.Join(from, ",")

	added, operator := make(chan error, 1), s.api.session()
	defer operator.close()
	go func() { added <- operator.AddMember(node, rest) }()
	s.dwell(0, 800*time.Millisecond) // so that the cut finds the add at any step
	if !s.inject("partition", target, progress, func() error { s.cluster.Partition(cut, from); return nil }) {
		return false
	}
	if progress && !s.settle("partition "+target) {
		return false
	}
	s.dwell(1500*time.Millisecond, 3*time.Second)
	if !s.inject("heal", target, true, func() error { s.cluster.Heal(); return nil }) || !s.settle("heal "+target) {
		return false
	}
	if !s.inject("add", node, true, func() error { return <-added }) || !s.settle("add "+node) {
		return false
	}
	return s.awaitCaughtUp(node, finished) && s.expectEveryNodeToVote()
}

// loseDisk takes the disk of a node while the last writes are only there and on
// other. behind was cut off and lacks them, and other is down, so the empty node is
// all that behind needs to lead. It must not help. Once other is back, the
// cluster goes on.
func (s *scenario) loseDisk(node, other, behind string) bool {
	both := []string{node, other}
	target := behind + " | " + strings.Join(both, ",")
	if !s.inject("partition", target, true, func() error {
		s.cluster.Partition([]string{behind}, both)
		_, err := s.cluster.WaitLeaderAmong(both, *flagRecovery)
		return err
	}) || !s.settle("partition "+target) {
		return false
	}
	s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	for _, id := range both {
		if !s.inject("kill", id, false, func() error { return s.cluster.Kill(id) }) {
			return false
		}
	}
	if !s.inject("heal", target, false, func() error { s.cluster.Heal(); return nil }) ||
		!s.inject("start-empty", node, false, func() error { return s.cluster.StartEmpty(node) }) {
		return false
	}
	// Some election timeouts, in which behind asks for votes.
	s.dwell(2*time.Second, 4*time.Second)
	if led := s.cluster.leaders([]string{node, behind}); len(led) > 0 {
		s.problem("%v leads with the vote of %s, which has lost its disk", led, node)
		return false
	}
	return s.inject("restart", other, true, func() error { return s.cluster.Restart(other) }) && s.settle("restart "+other)
}

// giveBack removes a node that waits with an empty disk, and adds it again.
func (s *scenario) giveBack(node string) bool {
	finished, rest := s.finishedSoFar(), s.cluster.Others(node)
	if !s.inject("remove", node, true, func() error { return s.api.RemoveMember(node, rest) }) || !s.settle("remove "+node) {
		return false
	}
	if !s.inject("add", node, true, func() error { return s.api.AddMember(node, rest) }) || !s.settle("add "+node) {
		return false
	}
	return s.awaitCaughtUp(node, finished) && s.expectEveryNodeToVote()
}

// cutDuringAnAdd picks the link that breaks while a node is added, a different
// one each round. progress says that two voters stay connected whether the new
// node votes yet or not.
func cutDuringAnAdd(round int, node, leader, follower string) (cut, from []string, progress bool) {
	switch round % 3 {
	case 0: // the new node gets nothing of the log
		return []string{node}, []string{leader}, true
	case 1: // the add loses the node that carries it out
		return []string{leader}, []string{follower, node}, false
	default: // the new node votes and does not know the other follower
		return []string{node}, []string{follower}, true
	}
}

// expectEveryNodeToVote checks that the cluster is as large again as it was.
func (s *scenario) expectEveryNodeToVote() bool {
	want := map[string]string{}
	for _, id := range s.cluster.ids {
		want[id] = string(membership.Voter)
	}
	var is map[string]string
	var err error
	for deadline := time.Now().Add(*flagRecovery); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if is, err = s.api.Suffrages(s.cluster.ids[0]); err == nil && maps.Equal(is, want) {
			return true
		}
	}
	s.problem("the members after a replacement are %v (%v), want the voters %v", is, err, slices.Sorted(maps.Keys(want)))
	return false
}
