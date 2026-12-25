package membership

import (
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var fourth = Member{ID: "n4", RaftAddr: "host-4:7000", HTTPAddr: "http://host-4:8080"}

func TestValidateMember(t *testing.T) {
	t.Parallel()
	for _, valid := range []Member{
		fourth,
		{ID: "codeq-3.codeq", RaftAddr: "codeq-3.codeq:7000", HTTPAddr: "https://codeq-3.codeq/base/"},
		{ID: "4", RaftAddr: "[2001:db8::4]:7000", HTTPAddr: "http://[2001:db8::4]:8080"},
	} {
		if err := valid.Validate(); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
	for _, tc := range []struct {
		field, value string
	}{
		{fieldID, ""},
		{fieldID, ".n4"},
		{fieldID, "n/4"},
		{fieldID, "n 4"},
		{fieldID, strings.Repeat("n", 201)},
		{fieldRaftAddr, ""},
		{fieldRaftAddr, "host-4"},
		{fieldRaftAddr, ":7000"},
		{fieldRaftAddr, "0.0.0.0:7000"},
		{fieldRaftAddr, "[::]:7000"},
		{fieldRaftAddr, "host-4:0"},
		{fieldRaftAddr, "host-4:65536"},
		{fieldRaftAddr, "host-4:http"},
		{fieldHTTPAddr, ""},
		{fieldHTTPAddr, "host-4:8080"},
		{fieldHTTPAddr, "ftp://host-4"},
		{fieldHTTPAddr, "http://"},
		{fieldHTTPAddr, "http://user:secret@host-4"},
		{fieldHTTPAddr, "http://host-4?a=b"},
		{fieldHTTPAddr, "http://host-4?"},
		{fieldHTTPAddr, "http://host-4#a"},
		{fieldHTTPAddr, "http://host-4:80 80"},
	} {
		m := fourth
		switch tc.field {
		case fieldID:
			m.ID = tc.value
		case fieldRaftAddr:
			m.RaftAddr = tc.value
		case fieldHTTPAddr:
			m.HTTPAddr = tc.value
		}
		var invalid *InvalidMemberError
		if err := m.Validate(); !errors.As(err, &invalid) || invalid.InvalidField() != tc.field || !errors.Is(err, domain.ErrInvalidRequest) ||
			!strings.Contains(err.Error(), "'"+tc.field+"' ") {
			t.Errorf("%s=%q: %v", tc.field, tc.value, err)
		}
		if strings.Contains(tc.value, "secret") {
			if err := m.Validate(); strings.Contains(err.Error(), "secret") {
				t.Errorf("the error repeats the password: %v", err)
			}
		}
	}
}

func TestMemberRecord(t *testing.T) {
	t.Parallel()
	m := Member{ID: "n4", RaftAddr: "host-4:7000", HTTPAddr: "http://host-4:8080//"}.Normalized()
	if m != fourth {
		t.Fatalf("normalized to %s", m)
	}
	if got, err := DecodeMember(m.Encode()); err != nil || got != m {
		t.Fatalf("read back as %v, %v", got, err)
	}
	// A later release may add fields.
	if got, err := DecodeMember([]byte(`{"id":"n4","raftAddr":"host-4:7000","httpAddr":"http://host-4:8080","zone":"b"}`)); err != nil || got != m {
		t.Fatalf("a record with a field of a later release: %v, %v", got, err)
	}
	for _, encoded := range []string{"", "{", "[]", `{"raftAddr":"host-4:7000"}`} {
		var malformed *MalformedMemberError
		if _, err := DecodeMember([]byte(encoded)); !errors.As(err, &malformed) || !strings.Contains(err.Error(), "malformed member record") {
			t.Errorf("%q: %v", encoded, err)
		}
	}
	if s := fourth.String(); s != "n4 (raft host-4:7000, http http://host-4:8080)" {
		t.Errorf("a member in a log reads %q", s)
	}
}

func TestCheckVersion(t *testing.T) {
	t.Parallel()
	cluster := clusterversion.State{ID: "ours", Version: 3}
	fits := clusterversion.Report{NodeID: "n4", Min: 2, Max: 3}
	pinned := clusterversion.Version(2)
	for name, change := range map[string]func(*clusterversion.Report){
		"a new node":                    func(*clusterversion.Report) {},
		"a node that was a member":      func(r *clusterversion.Report) { r.ClusterID = "ours"; r.Current = 3 },
		"a node that is ahead":          func(r *clusterversion.Report) { r.Max = 4 },
		"a node that holds the upgrade": func(r *clusterversion.Report) { r.Pin = &pinned },
	} {
		r := fits
		change(&r)
		if err := fourth.CheckVersion(cluster, r); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	var (
		node  *OtherNodeError
		other *OtherClusterError
		build *BuildError
	)
	for _, tc := range []struct {
		name   string
		change func(*clusterversion.Report)
		as     any
		text   string
	}{
		{"another node", func(r *clusterversion.Report) { r.NodeID = "n3" }, &node, "http://host-4:8080 is the node n3"},
		{"no Raft node", func(r *clusterversion.Report) { r.NodeID = "" }, &node, "without a node ID"},
		{"another cluster", func(r *clusterversion.Report) { r.ClusterID = "theirs" }, &other, "belongs to cluster theirs and this is cluster ours"},
		{"an old build", func(r *clusterversion.Report) { r.Min, r.Max = 1, 2 }, &build, "version 1 to 2 and this one is at 3"},
		{"a build that skips a release", func(r *clusterversion.Report) { r.Min, r.Max = 4, 5 }, &build, "version 4 to 5 and this one is at 3"},
	} {
		r := fits
		tc.change(&r)
		err := fourth.CheckVersion(cluster, r)
		if !errors.As(err, tc.as) || !errors.Is(err, domain.ErrMemberRefused) || !strings.HasPrefix(err.Error(), "n4 cannot join: ") || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v, want %T that says %q", tc.name, err, tc.as, tc.text)
		}
	}
}

func TestCheckNode(t *testing.T) {
	t.Parallel()
	addressIn := func(group int) string { return []string{"host-4:7000", "host-4:7001"}[group] }
	report := func(a, b Group) Node {
		a.Address, b.Address = "HOST-4:7000", "host-4:7001"
		return Node{ID: "n4", Groups: []Group{a, b}}
	}
	member := Group{Servers: append(group(up, up, up).Servers, Server{ID: "n4", RaftAddr: "host-4:7000", Voter: true})}
	half := Group{Servers: append(group(up, up, up).Servers, Server{ID: "n4", RaftAddr: "host-4:7000"})}
	three, own := group(up, up, up), Group{Servers: []Server{{ID: "n4", Voter: true}, {ID: "n0", Voter: true}}}

	for _, tc := range []struct {
		name  string
		ours  []Group
		node  Node
		known bool
	}{
		{"a new node", []Group{three, three}, report(Group{}, Group{}), false},
		{"a node that is half way in", []Group{half, three}, report(half, Group{}), false},
		{"a new member before it has heard of it", []Group{half, half}, report(Group{}, Group{}), false},
		{"a member", []Group{member, member}, report(member, member), true},
		{"a node that was removed", []Group{three, three}, report(three, member), true},
	} {
		if tc.known {
			tc.node.Cluster = "ours"
		}
		if err := fourth.CheckNode("ours", tc.ours, tc.node, addressIn); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	var (
		layout    *LayoutError
		announced *AnnouncedAddressError
		lostState *LostStateError
		ownGroup  *OwnGroupError
	)
	elsewhere := report(Group{}, Group{})
	elsewhere.Groups[1].Address = "[::]:7001"
	for _, tc := range []struct {
		name string
		ours []Group
		node Node
		as   any
		text string
	}{
		{"fewer shards", []Group{three, three}, Node{Groups: []Group{{}}}, &layout, "it has 1 shard groups and the cluster has 2"},
		{"another address", []Group{three, three}, elsewhere, &announced, "in group 1 it announces the Raft address [::]:7001, not host-4:7001"},
		{"a voter that has lost its disk", []Group{three, member}, report(Group{}, Group{}), &lostState, "votes in group 1 and its data directory is empty; remove n4 first"},
		{"a group of its own", []Group{three, three}, report(Group{}, own), &ownGroup, "its group 1 has members of its own (n0, n4)"},
	} {
		err := fourth.CheckNode("ours", tc.ours, tc.node, addressIn)
		if !errors.As(err, tc.as) || !errors.Is(err, domain.ErrMemberRefused) || !strings.HasPrefix(err.Error(), "n4 cannot join: ") || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v, want %T that says %q", tc.name, err, tc.as, tc.text)
		}
	}
}

func TestAStepOnOtherMembersCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	cause := errors.New("configuration changed since 7")
	err := &ChangedMeanwhileError{Group: 2, Cause: cause}
	if !errors.Is(err, cause) || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code || !strings.Contains(err.Error(), "group 2") {
		t.Errorf("error = %v with the code %s", err, domain.CodeOf(err))
	}
}

func TestUnreachableMemberCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	cause := errors.New("connection refused")
	err := &UnreachableError{ID: "n4", Addr: "http://host-4:8080", Cause: cause}
	if !errors.Is(err, cause) || domain.CodeOf(err) != domain.ErrMemberNotReady.Code || err.Error() != "n4 does not answer at http://host-4:8080: connection refused" {
		t.Errorf("%v with the code %s", err, domain.CodeOf(err))
	}
}
