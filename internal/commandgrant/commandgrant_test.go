package commandgrant

import (
	"reflect"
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
