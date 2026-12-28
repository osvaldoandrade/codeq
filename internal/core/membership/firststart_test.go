package membership

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A node that holds nothing of a cluster has the others to ask. What they say decides
// whether it was there before.
func TestHowAnEmptyNodeBegins(t *testing.T) {
	t.Parallel()
	const (
		silent = iota
		empty
		member // holds something of a cluster at version 0
		raised // is in a cluster every member has been in
		older  // a release that does not say whether it holds anything
		loser  // has gone on without lost members, at version 0
		alone  // runs without Raft, at its own version
	)
	yes, no := true, false
	answers := map[int]clusterversion.Report{
		empty:  {Max: 3, NodeID: "asked", Empty: &yes},
		member: {Max: 3, NodeID: "asked", Empty: &no},
		raised: {Max: 3, NodeID: "asked", Current: 1, ClusterID: "ours", Empty: &no},
		older:  {},
		loser:  {Max: 3, NodeID: "asked", Empty: &no, Losses: []string{"n4"}, Stayed: []string{"n2", "n3"}},
		alone:  {Max: 3, Current: 3, ClusterID: "its own"},
	}
	for _, tc := range []struct {
		name   string
		others []int // n2, n3
		// joins is what a node without raft.bootstrap does, and forms one with it.
		// from are the nodes that both come from.
		joins, forms Beginning
		from         string
	}{
		{"nobody answers", []int{silent, silent}, Undecided, Undecided, "n2 n3"},
		{"one is empty and the other may have everything", []int{empty, silent}, Undecided, Undecided, "n3"},
		{"all are empty", []int{empty, empty}, Undecided, FormsCluster, ""},
		{"another one has formed the cluster just now", []int{member, empty}, IsFounder, IsFounder, "n2"},
		{"all others hold something, at version 0", []int{member, member}, IsFounder, IsFounder, "n2 n3"},
		{"one that is behind, and one that does not answer", []int{member, silent}, Undecided, Undecided, "n3"},
		{"one that is behind, and one that knows better", []int{member, raised}, WaitsToBeAdded, WaitsToBeAdded, "n3"},
		{"the version has risen", []int{raised, raised}, WaitsToBeAdded, WaitsToBeAdded, "n2 n3"},
		{"the version has risen, and one does not answer", []int{silent, raised}, WaitsToBeAdded, WaitsToBeAdded, "n3"},
		{"the version has risen, and one has lost its directory too", []int{empty, raised}, WaitsToBeAdded, WaitsToBeAdded, "n3"},
		{"a cluster that has gone on without lost members", []int{loser, silent}, WaitsToBeAdded, WaitsToBeAdded, "n2"},
		{"older releases", []int{older, older}, IsFounder, FormsCluster, ""},
		{"an older release that does not answer", []int{older, silent}, Undecided, Undecided, "n3"},
		{"an older release and an empty node", []int{older, empty}, IsFounder, FormsCluster, ""},
		{"an older release and a member", []int{older, member}, IsFounder, IsFounder, "n3"},
		{"a node that nobody has given raft.enabled yet", []int{empty, alone}, Undecided, Undecided, "n3"},
		{"such a node, and the version has risen", []int{alone, raised}, WaitsToBeAdded, WaitsToBeAdded, "n3"},
		{"nobody to ask", nil, IsFounder, FormsCluster, ""},
	} {
		s := FirstStart{Answers: map[string]clusterversion.Report{}}
		for i, says := range tc.others {
			id := []string{"n2", "n3"}[i]
			s.Others = append(s.Others, id)
			if says != silent {
				s.Answers[id] = answers[says]
			}
		}
		slices.Reverse(s.Others) // the nodes come in no order
		for mayForm, want := range map[bool]Beginning{false: tc.joins, true: tc.forms} {
			s.MayForm = mayForm
			if got, from := s.Decide(); got != want || !slices.Equal(from, strings.Fields(tc.from)) {
				t.Errorf("%s, raft.bootstrap %v: %d from %q, want %d from %q", tc.name, mayForm, got, from, want, tc.from)
			}
		}
	}
}

// Before the node knows what it is, its clients go to another one, and whoever wants
// to add it waits.
func TestWhatAnUndecidedNodeSays(t *testing.T) {
	t.Parallel()
	for text, tc := range map[string]struct {
		err  error
		code string
	}{
		"still without an answer: n2, n3":                  {&UndecidedError{Silent: []string{"n2", "n3"}}, domain.ErrLeaderUnavailable.Code},
		"waits for the one that has raft.bootstrap":        {&UndecidedError{}, domain.ErrLeaderUnavailable.Code},
		"n4 holds nothing of a cluster and still asks":     {&StillAskingError{ID: "n4"}, domain.ErrMemberNotReady.Code},
		"n1 is a member of a cluster that was formed befo": {&OwnDataError{By: "n1"}, domain.ErrInternal.Code},
	} {
		if !strings.Contains(tc.err.Error(), text) || domain.CodeOf(tc.err) != tc.code {
			t.Errorf("%T: %v with the code %s, want %q and %s", tc.err, tc.err, domain.CodeOf(tc.err), text, tc.code)
		}
	}
	var asking *StillAskingError
	empty := Node{Undecided: true, Groups: []Group{{Address: "host-4:7000"}, {Address: "host-4:7001"}}}
	if err := fourth.CheckNode(Node{Groups: []Group{{}, {}}}, empty, func(group int) string { return empty.Groups[group].Address }); !errors.As(err, &asking) {
		t.Errorf("a node that still asks: %v", err)
	}
}
