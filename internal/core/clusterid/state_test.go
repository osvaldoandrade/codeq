package clusterid

import (
	"errors"
	"strings"
	"testing"
)

const (
	ownCluster   = "11111111-aaaa"
	otherCluster = "22222222-bbbb"
)

func TestStateSurvivesTheStore(t *testing.T) {
	want := State{ID: ownCluster}
	encoded := want.Encode()
	if string(encoded) != `{"clusterId":"11111111-aaaa"}` {
		t.Fatalf("stored form = %s", encoded)
	}
	got, err := DecodeState(encoded)
	if err != nil || got != want {
		t.Fatalf("DecodeState = %+v, %v", got, err)
	}
}

func TestDecodeStateRefusesWhatIsNotARecord(t *testing.T) {
	for _, encoded := range []string{``, `{`, `[]`, `{}`, `{"clusterId":""}`} {
		_, err := DecodeState([]byte(encoded))
		var malformed *MalformedStateError
		if !errors.As(err, &malformed) || !strings.Contains(err.Error(), "malformed cluster record") {
			t.Errorf("DecodeState(%q) = %v, want a MalformedStateError", encoded, err)
		}
	}
}

func TestMembershipJoinsOneClusterForGood(t *testing.T) {
	m := NewMembership("")
	if m.ID() != "" || m.Formed() {
		t.Fatalf("a new node names cluster %q, formed %t", m.ID(), m.Formed())
	}
	first := State{ID: ownCluster}
	if err := m.Check(first); err != nil {
		t.Fatalf("a node without a cluster is refused: %v", err)
	}
	if formed := m.Observe(first); formed || m.ID() != ownCluster || !m.Formed() {
		t.Fatalf("after joining: formed before %t, cluster %q, formed %t", formed, m.ID(), m.Formed())
	}
	if err := m.Check(first); err != nil {
		t.Fatalf("the record of its own cluster is refused: %v", err)
	}
	if formed := m.Observe(first); !formed {
		t.Fatal("the second record found a node that held none")
	}

	err := m.Check(State{ID: otherCluster})
	var foreign *ForeignClusterError
	if !errors.As(err, &foreign) || foreign.Own != ownCluster || foreign.Other != otherCluster {
		t.Fatalf("another cluster: %v, want a ForeignClusterError", err)
	}
	for _, want := range []string{ownCluster, otherCluster, "empty directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message does not mention %q: %s", want, err)
		}
	}
}

// A node whose directory names a cluster belongs to it before it holds the record.
func TestMembershipOfADirectoryThatNamesACluster(t *testing.T) {
	m := NewMembership(ownCluster)
	if m.ID() != ownCluster || m.Formed() {
		t.Fatalf("cluster %q, formed %t", m.ID(), m.Formed())
	}
	var foreign *ForeignClusterError
	if err := m.Check(State{ID: otherCluster}); !errors.As(err, &foreign) {
		t.Fatalf("another cluster: %v, want a ForeignClusterError", err)
	}
}

func TestForeignClusterErrorNamesThePeerThatAnswered(t *testing.T) {
	err := &ForeignClusterError{Own: ownCluster, Other: otherCluster, Peer: "node-2"}
	if !strings.Contains(err.Error(), "peer node-2 is cluster "+otherCluster) {
		t.Fatalf("message = %s", err)
	}
}

func TestAServerWithoutRaftNamesNoNode(t *testing.T) {
	if !(Report{DataFormat: 3, ClusterID: ownCluster, Formed: true}).WithoutRaft() {
		t.Error("a report without a node ID is taken for one of a Raft node")
	}
	if (Report{DataFormat: 3, NodeID: "node-1"}).WithoutRaft() {
		t.Error("a report with a node ID is taken for one of a server without Raft")
	}
}
