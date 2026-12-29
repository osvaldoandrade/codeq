package callbacks

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
)

var noon = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func dueAt(tenant, destination string, at time.Time) callback.LaneDue {
	return callback.LaneDue{Lane: callback.Lane{TenantID: tenant, Destination: destination}, DueAt: at}
}

func one(string) int { return 1 }

// TestTenantsTakeTurns, whatever they have to deliver, and so do the destinations
// of each.
func TestTenantsTakeTurns(t *testing.T) {
	t.Parallel()
	a := newAgenda()
	for i := range 3 {
		a.add(dueAt("acme", fmt.Sprintf("r%d", i), noon.Add(-time.Hour)))
	}
	a.add(dueAt("umbrella", "r0", noon))
	a.add(dueAt("wayne", "r0", noon.Add(time.Second)))
	served := func(now time.Time, take func(string) int) (got []string) {
		for range 8 {
			if l, n := a.next(now, take); l != nil && n == 1 {
				got = append(got, l.TenantID+"/"+l.Destination)
			}
		}
		return got
	}
	want := []string{"acme/r0", "umbrella/r0", "acme/r1", "umbrella/r0", "acme/r2", "umbrella/r0", "acme/r0", "umbrella/r0"}
	if got := served(noon, one); !slices.Equal(got, want) {
		t.Errorf("served %v, want %v", got, want)
	}
	// wayne has not had a turn yet.
	want = []string{"wayne/r0", "acme/r1", "umbrella/r0", "wayne/r0", "acme/r2", "umbrella/r0", "wayne/r0", "acme/r0"}
	if got := served(noon.Add(time.Second), one); !slices.Equal(got, want) {
		t.Errorf("a second later served %v, want %v", got, want)
	}
	// A destination without a slot loses nothing but its turn.
	busy := func(destination string) int {
		if destination == "r0" {
			return 0
		}
		return 1
	}
	if got := served(noon.Add(time.Second), busy); !slices.Equal(got, []string{"acme/r1", "acme/r2", "acme/r1", "acme/r2", "acme/r1", "acme/r2", "acme/r1", "acme/r2"}) {
		t.Errorf("while r0 is busy served %v", got)
	}
}

func TestTheFirstCallbackOfALaneCounts(t *testing.T) {
	t.Parallel()
	a := newAgenda()
	if at := a.readyAfter(noon); !at.IsZero() {
		t.Fatalf("an empty agenda is ready at %s", at)
	}
	a.add(dueAt("acme", "r0", noon.Add(3*time.Second)))
	a.add(dueAt("acme", "r0", noon.Add(2*time.Second)))
	a.add(dueAt("acme", "r0", noon.Add(4*time.Second)))
	a.add(dueAt("acme", "r1", noon.Add(5*time.Second)))
	if at := a.readyAfter(noon); a.lanes != 2 || !at.Equal(noon.Add(2*time.Second)) {
		t.Fatalf("%d lanes, the first is ready at %s", a.lanes, at)
	}
	if l, _ := a.next(noon.Add(2*time.Second-1), one); l != nil {
		t.Fatalf("%+v is served too early", l)
	}
	l, _ := a.next(noon.Add(2*time.Second), one)
	if l == nil || !l.from.Equal(noon.Add(2*time.Second)) {
		t.Fatalf("served %+v", l)
	}
	l.hold = noon.Add(time.Minute)
	if at := a.readyAfter(noon.Add(2 * time.Second)); !at.Equal(noon.Add(5 * time.Second)) {
		t.Fatalf("the next lane is ready at %s", at)
	}
	a.drop(a.tenants["acme"].lanes["r1"])
	if at := a.readyAfter(noon); !at.Equal(l.hold) || a.lanes != 1 {
		t.Fatalf("a lane on hold is ready at %s, want %s", at, l.hold)
	}
	if next, _ := a.next(l.hold, one); next != l {
		t.Fatalf("after the hold %+v is served", next)
	}
	if a.drop(l); a.lanes != 0 || len(a.tenants) != 0 || a.line.Len() != 0 {
		t.Fatalf("an empty agenda has %d lanes of %d tenants", a.lanes, len(a.tenants))
	}
}

// fill adds lanes of a tenant and returns how many it has then.
func fill(a *agenda, tenant string, lanes int) int {
	for i := range lanes {
		a.add(dueAt(tenant, fmt.Sprintf("r%d", i), noon))
	}
	if known := a.tenants[tenant]; known != nil {
		return len(known.lanes)
	}
	return 0
}

// TestATenantKeepsItsShare: the room for another one comes from whoever has more.
func TestATenantKeepsItsShare(t *testing.T) {
	t.Parallel()
	a := newAgenda()
	fill(a, "acme", maxLanes/4)
	fill(a, "umbrella", maxLanes)
	for _, tenant := range []string{"wayne", "stark"} {
		if n := fill(a, tenant, 1); n != 1 {
			t.Fatalf("%s has %d lanes, want 1", tenant, n)
		}
	}
	if acme, umbrella := len(a.tenants["acme"].lanes), len(a.tenants["umbrella"].lanes); acme != maxLanes/4 || umbrella != maxLanes-maxLanes/4-2 {
		t.Fatalf("the one with its share has %d lanes and the one with more has %d", acme, umbrella)
	}
}

// TestNobodyFillsTheAgendaAlone: when there is no more room, a tenant that has
// less than its share takes it from one that has more.
func TestNobodyFillsTheAgendaAlone(t *testing.T) {
	t.Parallel()
	a := newAgenda()
	if n := fill(a, "acme", maxLanes); n != maxLanes || a.missed {
		t.Fatalf("one tenant has %d lanes, missed %v", n, a.missed)
	}
	if n := fill(a, "acme", maxLanes+100); n != maxLanes || !a.missed {
		t.Fatalf("one tenant has %d lanes, missed %v", n, a.missed)
	}
	a.missed = false
	if n := fill(a, "umbrella", 3); n != 3 || a.lanes != maxLanes || !a.missed {
		t.Fatalf("the second tenant has %d of 3 lanes, there are %d in all, missed %v", n, a.lanes, a.missed)
	}
	if n := fill(a, "wayne", maxLanes); n != maxLanes/3 || a.lanes != maxLanes {
		t.Fatalf("the third tenant has %d lanes of %d, want its share", n, a.lanes)
	}
	if n := len(a.tenants["acme"].lanes); n != maxLanes-maxLanes/3-3 {
		t.Fatalf("the first tenant has %d lanes left", n)
	}
	// What is left still works: every lane is served once in as many turns.
	served := map[callback.Lane]int{}
	for range 3 * maxLanes {
		if l, _ := a.next(noon, one); l != nil {
			served[l.Lane]++
			a.drop(l)
		}
	}
	if len(served) != maxLanes || a.lanes != 0 || len(a.tenants) != 0 {
		t.Fatalf("%d lanes were served, %d are left", len(served), a.lanes)
	}
}

// TestMoreTenantsThanLanes: the agenda has no share for another one, and says so.
func TestMoreTenantsThanLanes(t *testing.T) {
	t.Parallel()
	a := newAgenda()
	for i := range maxLanes + 10 {
		a.add(dueAt(fmt.Sprintf("tenant-%d", i), "r0", noon))
	}
	if a.lanes != maxLanes || len(a.tenants) != maxLanes || !a.missed {
		t.Fatalf("%d lanes of %d tenants, missed %v", a.lanes, len(a.tenants), a.missed)
	}
}

// BenchmarkAgendaOfBusyLanes is a round in which every lane is due and none gets a
// slot.
func BenchmarkAgendaOfBusyLanes(b *testing.B) {
	a := newAgenda()
	for i := range maxLanes {
		a.add(dueAt(fmt.Sprintf("tenant-%d", i%100), fmt.Sprintf("%016x", i), noon))
	}
	s := NewSlots()
	for i := range maxSilent {
		s.take(fmt.Sprintf("receiver-%d", i), 1)
	}
	for b.Loop() {
		if l, _ := a.next(noon, func(destination string) int { return s.take(destination, perTurn) }); l != nil {
			b.Fatal("a lane got a slot")
		}
		a.readyAfter(noon)
	}
}
