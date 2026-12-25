package clusterversion

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	ownCluster   = "11111111-aaaa"
	otherCluster = "22222222-bbbb"
)

func TestStateSurvivesTheStore(t *testing.T) {
	want := State{ID: ownCluster, Version: 3}
	encoded := want.Encode()
	if string(encoded) != `{"clusterId":"11111111-aaaa","clusterVersion":3}` {
		t.Fatalf("stored form = %s", encoded)
	}
	got, err := DecodeState(encoded)
	if err != nil || got != want {
		t.Fatalf("DecodeState = %+v, %v", got, err)
	}
	// A later release may add fields; this one reads past them.
	if got, err := DecodeState([]byte(`{"clusterId":"11111111-aaaa","clusterVersion":3,"later":true}`)); err != nil || got != want {
		t.Fatalf("with an unknown field: %+v, %v", got, err)
	}
}

func TestDecodeStateRefusesWhatIsNotARecord(t *testing.T) {
	for _, encoded := range []string{``, `{`, `[]`, `{}`, `{"clusterVersion":1}`, `{"clusterId":"x","clusterVersion":-1}`} {
		_, err := DecodeState([]byte(encoded))
		var malformed *MalformedStateError
		if !errors.As(err, &malformed) || !strings.Contains(err.Error(), "malformed cluster record") {
			t.Errorf("DecodeState(%q) = %v, want a MalformedStateError", encoded, err)
		}
	}
}

func TestRangeCheck(t *testing.T) {
	r := Range{Min: 2, Max: 4}
	for _, v := range []Version{2, 3, 4} {
		if err := r.Check(v); err != nil {
			t.Errorf("Check(%d) = %v", v, err)
		}
	}
	cases := map[Version][]string{
		5: {"version 5", "supports 4 at most", "backup"},
		1: {"version 1", "needs at least 2", "cannot skip"},
	}
	for v, words := range cases {
		err := r.Check(v)
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) || unsupported.Cluster != v || unsupported.Build != r {
			t.Fatalf("Check(%d) = %v, want an UnsupportedError", v, err)
		}
		for _, word := range words {
			if !strings.Contains(err.Error(), word) {
				t.Errorf("the message for version %d does not mention %q: %s", v, word, err)
			}
		}
	}
}

func TestMembershipJoinsOneClusterForGood(t *testing.T) {
	gate := NewGate()
	m := NewMembership(Range{Min: 0, Max: 3}, "", gate)
	if m.ID() != "" {
		t.Fatalf("a new node names cluster %q", m.ID())
	}
	first := State{ID: ownCluster, Version: 1}
	if err := m.Check(first); err != nil {
		t.Fatalf("a node without a cluster is refused: %v", err)
	}
	if from := m.Observe(first); from != 0 || m.ID() != ownCluster || gate.Version() != 1 {
		t.Fatalf("after joining: from %d, cluster %q, version %d", from, m.ID(), gate.Version())
	}
	if err := m.Check(State{ID: ownCluster, Version: 3}); err != nil {
		t.Fatalf("a raise within the range is refused: %v", err)
	}

	err := m.Check(State{ID: otherCluster, Version: 1})
	var foreign *ForeignClusterError
	if !errors.As(err, &foreign) || foreign.Own != ownCluster || foreign.Other != otherCluster {
		t.Fatalf("another cluster: %v, want a ForeignClusterError", err)
	}
	for _, want := range []string{ownCluster, otherCluster, "empty directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message does not mention %q: %s", want, err)
		}
	}
	var unsupported *UnsupportedError
	if err := m.Check(State{ID: ownCluster, Version: 4}); !errors.As(err, &unsupported) {
		t.Fatalf("a version above the build's: %v, want an UnsupportedError", err)
	}
}

func TestForeignClusterErrorNamesThePeerThatAnswered(t *testing.T) {
	err := &ForeignClusterError{Own: ownCluster, Other: otherCluster, Peer: "node-2"}
	if !strings.Contains(err.Error(), "peer node-2 is cluster "+otherCluster) {
		t.Fatalf("message = %s", err)
	}
}

func TestReportSaysWhatTheNodeAccepts(t *testing.T) {
	pin := func(v Version) *Version { return &v }
	cases := map[string]struct {
		report Report
		want   Version
	}{
		"no pin":                 {Report{Max: 5}, 5},
		"pinned below the build": {Report{Max: 5, Pin: pin(2)}, 2},
		"pinned at zero":         {Report{Max: 5, Pin: pin(0)}, 0},
		"pinned above the build": {Report{Max: 5, Pin: pin(9)}, 5},
	}
	for name, tc := range cases {
		if got := tc.report.Accepts(); got != tc.want {
			t.Errorf("%s: Accepts() = %d, want %d", name, got, tc.want)
		}
	}
	// The body of an older release has none of the fields.
	var old Report
	if err := json.Unmarshal([]byte(`{"version":"0.6.0","commit":"abc"}`), &old); err != nil || old.Accepts() != 0 {
		t.Fatalf("a report without versions accepts %d (%v), want 0", old.Accepts(), err)
	}
}
