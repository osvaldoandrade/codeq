package remote

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestSplitAddresses(t *testing.T) {
	got := SplitAddresses(" a:1, b:2 ,,c:3,")
	if want := []string{"a:1", "b:2", "c:3"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := SplitAddresses(" , "); got != nil {
		t.Fatalf("a setting without an address gives %q", got)
	}
}

func TestAddressesBeginAnywhereAndGoRound(t *testing.T) {
	nodes := []string{"a", "b", "c"}
	first := map[string]bool{}
	for range 200 {
		first[NewAddresses(nodes).Current()] = true
	}
	if len(first) != len(nodes) {
		t.Errorf("200 clients begin with %v, want some with every node", first)
	}

	a := NewAddresses(nodes)
	begin := slices.Index(nodes, a.Current())
	for i := range 2 * len(nodes) {
		want := nodes[(begin+i)%len(nodes)]
		if got := a.Current(); got != want {
			t.Fatalf("node %d is %q, want %q", i, got, want)
		}
		a.Leave(want)
		a.Leave(want) // another request that failed at the same node
	}
}

func TestAddressesFollowTheLeader(t *testing.T) {
	a := NewAddresses([]string{"a", "b"})
	first := a.Current()
	other := map[string]string{"a": "b", "b": "a"}[first]

	a.Follow(other, "x") // from a node that was left already
	if got := a.Current(); got != first {
		t.Fatalf("the word of a node that was left leads to %q", got)
	}
	a.Follow(first, "")
	if got := a.Current(); got != first {
		t.Fatalf("a node that knows no leader leads to %q", got)
	}
	a.Follow(first, "leader")
	if got := a.Current(); got != "leader" {
		t.Fatalf("got %q, want the leader", got)
	}
	a.Leave("leader")
	if got := a.Current(); got != other {
		t.Fatalf("after a leader that does not answer comes %q, want %q: the node that named it does not lead", got, other)
	}
}

func TestBackoffGrows(t *testing.T) {
	var b Backoff
	for _, step := range []time.Duration{50, 100, 200, 400, 800, 1600, 3200, 5000, 5000} {
		step *= time.Millisecond
		if got := b.Next(0); got > step || got < step/2 {
			t.Fatalf("a pause of %v, want %v to %v", got, step/2, step)
		}
	}
	if got := b.Next(30 * time.Second); got < 30*time.Second || got > 38*time.Second {
		t.Errorf("a pause of %v, want the 30s of the server and a little more", got)
	}
	b.Reset()
	if got := b.Next(0); got > firstPause {
		t.Errorf("the first pause after a success is %v", got)
	}
}

// Clients that fail together come back one by one: half of each pause is left to chance.
func TestPausesAreSpread(t *testing.T) {
	const clients = 64
	pauses := map[time.Duration]bool{}
	for range clients {
		var b Backoff
		pauses[b.Next(0)] = true
	}
	if len(pauses) < clients*3/4 {
		t.Errorf("%d clients have only %d different pauses", clients, len(pauses))
	}
}

func TestBackoffWaitEndsWithTheContext(t *testing.T) {
	var b Backoff
	if !b.Wait(t.Context(), 0) {
		t.Error("the wait ended before its time")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b.Wait(ctx, time.Hour) {
		t.Error("the wait outlived its context")
	}
}
