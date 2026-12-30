package commandgrant

import (
	"reflect"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestIsReserved(t *testing.T) {
	for _, tc := range []struct {
		cmd  domain.Command
		want bool
	}{
		{"cf-logs", true},
		{"cf-communications", true},
		{"CF-Logs", true},
		{" cf-logs", true},
		{"cf-", true},
		{"GENERATE_MASTER", false},
		{"cfx-logs", false},
		{"logs-cf-", false},
		{"", false},
	} {
		if got := IsReserved(tc.cmd); got != tc.want {
			t.Errorf("IsReserved(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestWildcardNeverAllowsReservedCommands(t *testing.T) {
	g := FromEventTypes([]string{Wildcard})
	if !g.Wildcard() {
		t.Fatal("wildcard grant not detected")
	}
	if !g.Allows("GENERATE_MASTER") || !g.Allows("topic-a") {
		t.Fatal("wildcard must still allow ordinary commands")
	}
	for _, cmd := range []domain.Command{"cf-logs", "cf-communications", "CF-LOGS", " cf-logs"} {
		if g.Allows(cmd) {
			t.Errorf("wildcard allows reserved command %q", cmd)
		}
	}
	if g.AllowsAll([]domain.Command{"GENERATE_MASTER", "cf-logs"}) {
		t.Fatal("AllowsAll accepted a reserved command for a wildcard grant")
	}
}

func TestExplicitReservedGrantIsUnchanged(t *testing.T) {
	g := FromEventTypes([]string{"cf-logs"})
	if g.Wildcard() {
		t.Fatal("explicit grant reported as wildcard")
	}
	if !g.Allows("cf-logs") || !g.AllowsAll([]domain.Command{"cf-logs"}) {
		t.Fatal("explicit cf-logs grant must allow cf-logs")
	}
	if g.Allows("cf-communications") || g.Allows("GENERATE_MASTER") {
		t.Fatal("explicit grant allowed a command it does not name")
	}
	if got := g.Explicit(); !reflect.DeepEqual(got, []domain.Command{"cf-logs"}) {
		t.Fatalf("Explicit() = %v", got)
	}
}

func TestWildcardPlusExplicitReservedGrant(t *testing.T) {
	g := FromEventTypes([]string{Wildcard, "cf-logs"})
	if !g.Allows("cf-logs") || !g.Allows("GENERATE_MASTER") {
		t.Fatal("named cf-logs and ordinary commands must be allowed")
	}
	if g.Allows("cf-communications") {
		t.Fatal("wildcard extended to an unnamed reserved command")
	}
}

// TestTheUnrestrictedGrantIsTheWildcardWithoutAList: it covers what the
// wildcard covers and nothing more, names no command, and creates no reserved
// one.
func TestTheUnrestrictedGrantIsTheWildcardWithoutAList(t *testing.T) {
	g, wildcard := Unrestricted(), FromEventTypes([]string{Wildcard})
	if !g.Wildcard() || g.Explicit() != nil {
		t.Fatalf("the wildcard %v and the names %q, want the wildcard and no name", g.Wildcard(), g.Explicit())
	}
	ordinary := []domain.Command{"GENERATE_MASTER", "topic-a", "cfx-logs"}
	reserved := []domain.Command{"cf-logs", "cf-communications", "CF-LOGS", " cf-logs", "cf-"}
	for _, cmd := range append(slices.Clone(ordinary), reserved...) {
		if g.Allows(cmd) != wildcard.Allows(cmd) || g.MayCreate(cmd) != wildcard.MayCreate(cmd) {
			t.Errorf("%q: allowed %v and created %v, and the wildcard says %v and %v", cmd, g.Allows(cmd), g.MayCreate(cmd), wildcard.Allows(cmd), wildcard.MayCreate(cmd))
		}
	}
	for _, cmd := range reserved {
		if g.Allows(cmd) || g.MayCreate(cmd) || g.AllowsAll([]domain.Command{"topic-a", cmd}) {
			t.Errorf("the reserved command %q is claimed or created without its name", cmd)
		}
	}
	if !g.AllowsAll(ordinary) {
		t.Errorf("%q are not all allowed", ordinary)
	}
	// A claim names its commands: the grant has none to stand in for them.
	if got := g.ForClaim(nil); got != nil {
		t.Errorf("a claim without commands is for %q, want nothing", got)
	}
	if got := g.ForClaim([]domain.Command{" ", ""}); len(got) != 0 {
		t.Errorf("a claim for blanks is for %q, want nothing", got)
	}
	mixed := []domain.Command{"GENERATE_MASTER", "cf-logs", " ", "topic-a"}
	if got, want := g.Filter(mixed), wildcard.Filter(mixed); !reflect.DeepEqual(got, want) || len(got) != 2 {
		t.Errorf("Filter() = %q, and the wildcard gives %q", got, want)
	}
	// The grant of no token at all is another one: it covers nothing.
	if none := (Grant{}); none.Wildcard() || none.Allows("topic-a") || none.Explicit() != nil {
		t.Errorf("the zero grant covers something: %+v", none)
	}
}

// TestABlankEventTypeGrantsNothing: a grant of blank entries only is no grant,
// and a blank entry next to others adds nothing to them.
func TestABlankEventTypeGrantsNothing(t *testing.T) {
	blanks := []domain.Command{"", " ", "\t"}
	for _, eventTypes := range [][]string{nil, {}, {""}, {" "}, {"", "\t", " \n"}} {
		g := FromEventTypes(eventTypes)
		if !None(eventTypes) || g.Wildcard() || g.Explicit() != nil {
			t.Errorf("%q: None is %v and the grant %+v, want no grant", eventTypes, None(eventTypes), g)
		}
		for _, cmd := range append([]domain.Command{"render", "cf-logs"}, blanks...) {
			if g.Allows(cmd) {
				t.Errorf("%q allows %q", eventTypes, cmd)
			}
		}
	}
	for _, tc := range []struct {
		eventTypes []string
		wildcard   bool
		names      []domain.Command
	}{
		{[]string{Wildcard}, true, nil},
		{[]string{" ", Wildcard}, true, nil},
		{[]string{"", "render", "\t"}, false, []domain.Command{"render"}},
		{[]string{"cf-logs", " ", Wildcard, "render"}, true, []domain.Command{"cf-logs", "render"}},
	} {
		g := FromEventTypes(tc.eventTypes)
		if None(tc.eventTypes) || g.Wildcard() != tc.wildcard || !reflect.DeepEqual(g.Explicit(), tc.names) {
			t.Errorf("%q: None is %v, the wildcard %v and the names %q; want the wildcard %v and the names %q", tc.eventTypes, None(tc.eventTypes), g.Wildcard(), g.Explicit(), tc.wildcard, tc.names)
		}
		for _, cmd := range blanks {
			if !tc.wildcard && g.Allows(cmd) {
				t.Errorf("%q allows %q", tc.eventTypes, cmd)
			}
		}
	}
}

// TestAClaimIsForWhatItRequestsOrWhatTheGrantNames: a claim that names no
// command is for the ones the grant names, and the wildcard names none.
func TestAClaimIsForWhatItRequestsOrWhatTheGrantNames(t *testing.T) {
	for name, tc := range map[string]struct {
		eventTypes      []string
		requested, want []domain.Command
	}{
		"it names a command":                  {[]string{"a", "b"}, []domain.Command{"b"}, []domain.Command{"b"}},
		"it names several, in its order":      {[]string{"a", "b"}, []domain.Command{"b", "a"}, []domain.Command{"b", "a"}},
		"it names none":                       {[]string{"a", "b"}, nil, []domain.Command{"a", "b"}},
		"it names only blanks":                {[]string{"a"}, []domain.Command{"", " "}, []domain.Command{"a"}},
		"it names a command and a blank":      {[]string{"a", "b"}, []domain.Command{" ", "b"}, []domain.Command{"b"}},
		"it names one the grant does not":     {[]string{"a"}, []domain.Command{"c"}, []domain.Command{"c"}},
		"the wildcard, and it names one":      {[]string{Wildcard}, []domain.Command{"a"}, []domain.Command{"a"}},
		"the wildcard, and it names none":     {[]string{Wildcard}, nil, nil},
		"the wildcard, and it names a blank":  {[]string{Wildcard}, []domain.Command{" "}, nil},
		"the wildcard and names, and no name": {[]string{Wildcard, "cf-logs"}, nil, []domain.Command{"cf-logs"}},
	} {
		requested := append([]domain.Command(nil), tc.requested...)
		if got := FromEventTypes(tc.eventTypes).ForClaim(tc.requested); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: a claim for %q under %q is for %q, want %q", name, tc.requested, tc.eventTypes, got, tc.want)
		}
		if !reflect.DeepEqual(tc.requested, requested) {
			t.Errorf("%s: the request changed to %q, was %q", name, tc.requested, requested)
		}
	}
}

func TestFilterDropsReservedAndBlankForWildcard(t *testing.T) {
	g := FromEventTypes([]string{Wildcard})
	got := g.Filter([]domain.Command{"GENERATE_MASTER", "cf-logs", " ", "topic-a", "cf-communications"})
	want := []domain.Command{"GENERATE_MASTER", "topic-a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Filter() = %v, want %v", got, want)
	}
}

func TestExplicitDeduplicatesAndKeepsOrder(t *testing.T) {
	g := FromEventTypes([]string{"b", "", "a", "b", Wildcard})
	if got := g.Explicit(); !reflect.DeepEqual(got, []domain.Command{"b", "a"}) {
		t.Fatalf("Explicit() = %v", got)
	}
	out := g.Explicit()
	out[0] = "mutated"
	if g.Explicit()[0] != "b" {
		t.Fatal("Explicit() returned the internal slice")
	}
}

// Access-security finding 7 (CFP-122 contracts §8): a create of a reserved
// command needs a grant that names it exactly; the wildcard and an absent
// grant (legacy producer, codeq:admin) never create one.
func TestMayCreate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		eventTypes []string
		cmd        domain.Command
		want       bool
	}{
		{"wildcard ordinary", []string{Wildcard}, "GENERATE_MASTER", true},
		{"no grant ordinary", nil, "GENERATE_MASTER", true},
		{"other name ordinary", []string{"topic-a"}, "topic-b", true},
		{"wildcard reserved", []string{Wildcard}, "cf-logs", false},
		{"wildcard reserved upper", []string{Wildcard}, "CF-Communications", false},
		{"wildcard reserved padded", []string{Wildcard}, "  cf-logs ", false},
		{"no grant reserved", nil, "cf-communications", false},
		{"empty grant reserved", []string{""}, "cf-logs", false},
		{"other reserved name", []string{"cf-logs"}, "cf-communications", false},
		{"wildcard plus other name", []string{Wildcard, "cf-logs"}, "cf-communications", false},
		{"case differs from grant", []string{"cf-logs"}, "CF-LOGS", false},
		{"exact logs", []string{"cf-logs"}, "cf-logs", true},
		{"exact communications", []string{"cf-communications"}, "cf-communications", true},
		{"exact with wildcard", []string{Wildcard, "cf-logs"}, "cf-logs", true},
	} {
		if got := FromEventTypes(tc.eventTypes).MayCreate(tc.cmd); got != tc.want {
			t.Errorf("%s: MayCreate(%q) with %q = %v, want %v", tc.name, tc.cmd, tc.eventTypes, got, tc.want)
		}
	}
}
