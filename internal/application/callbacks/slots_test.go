package callbacks

import (
	"fmt"
	"testing"
	"time"
)

// TestADestinationEarnsItsSlots: it gets more with every answer, fewer with every
// silence, and one is always left to find out whether it is back.
func TestADestinationEarnsItsSlots(t *testing.T) {
	t.Parallel()
	s := NewSlots()
	limit := func() int {
		n := s.take("receiver", maxInProgress)
		s.giveBack("receiver", n)
		return n
	}
	attempt := func(answered bool, began time.Time) {
		if s.take("receiver", 1) != 1 {
			t.Fatal("there is no slot for an attempt")
		}
		s.learn("receiver", answered, began)
		s.giveBack("receiver", 1)
	}
	if n := limit(); n != firstPerDestination {
		t.Fatalf("a new destination gets %d slots, want %d", n, firstPerDestination)
	}
	for _, want := range []int{16, 32, 64, 64} {
		if attempt(true, time.Time{}); limit() != want {
			t.Fatalf("after an answer it gets %d slots, want %d", limit(), want)
		}
	}
	began := time.Now()
	for _, want := range []int{32, 16, 8, 4, 2, 1, 1, 1} {
		began = began.Add(time.Minute)
		if attempt(false, began); limit() != want || !s.silentAt("receiver").Equal(began) {
			t.Fatalf("after an attempt without an answer it gets %d slots, want %d; silent since %s", limit(), want, s.silentAt("receiver"))
		}
	}
	if attempt(true, began); limit() != 2 || !s.silentAt("receiver").IsZero() || !s.silentAt("nobody").IsZero() {
		t.Fatalf("after it is back it gets %d slots, silent since %s", limit(), s.silentAt("receiver"))
	}
	if s.taken != 0 || s.silent != 0 {
		t.Fatalf("%d slots are taken in the end, %d for the silent", s.taken, s.silent)
	}
}

// TestSilentDestinationsShareHalf: those that answer have the rest, also when one
// of them changes sides while it has deliveries in progress.
func TestSilentDestinationsShareHalf(t *testing.T) {
	t.Parallel()
	s := NewSlots()
	took := 0
	for i := range 100 {
		took += s.take(fmt.Sprintf("new-%d", i), perTurn)
	}
	if took != maxSilent {
		t.Fatalf("destinations that nobody knows have %d slots, want %d", took, maxSilent)
	}
	s.learn("new-0", true, time.Time{})
	if n := s.take("new-99", perTurn); n != firstPerDestination {
		t.Fatalf("after one of them answered there are %d slots for the others, want those that it has", n)
	}
	if n := s.take("new-0", maxInProgress); n != 2*firstPerDestination-perTurn {
		t.Fatalf("the one that answered gets %d more", n)
	}
	s.learn("new-0", false, time.Now())
	if s.silent != maxSilent+2*firstPerDestination || s.take("new-98", 1) != 0 {
		t.Fatalf("%d slots are taken for the silent", s.silent)
	}
	s.giveBack("new-0", 2*firstPerDestination)
	if s.silent != maxSilent || s.taken != maxSilent {
		t.Fatalf("%d slots are taken, %d for the silent", s.taken, s.silent)
	}
}

// TestWhoeverGotNoSlotIsWoken, once, and nobody is woken who did not ask.
func TestWhoeverGotNoSlotIsWoken(t *testing.T) {
	t.Parallel()
	s := NewSlots()
	woken := 0
	s.onFreed(func() { woken++ })
	n := s.take("receiver", maxInProgress)
	s.giveBack("receiver", 1)
	if woken != 0 {
		t.Fatal("somebody was woken without need")
	}
	if s.take("receiver", 1) != 1 || s.take("receiver", 1) != 0 {
		t.Fatal("the destination does not have the slots it had")
	}
	s.giveBack("receiver", 0)
	if woken != 0 {
		t.Fatal("somebody was woken for nothing")
	}
	s.giveBack("receiver", 1)
	s.giveBack("receiver", 1)
	if woken != 1 {
		t.Fatalf("woken %d times, want once", woken)
	}
	s.giveBack("receiver", n-2)

	for i := 0; !s.full(); i++ {
		name := fmt.Sprintf("receiver-%d", i)
		s.take(name, 1)
		s.learn(name, true, time.Time{})
	}
	if s.taken != maxInProgress {
		t.Fatalf("the slots are full with %d", s.taken)
	}
	if s.giveBack("receiver-0", 1); woken != 2 || s.full() {
		t.Fatalf("woken %d times, want once more", woken)
	}
}

// TestIdleDestinationsAreForgotten when there are too many, and never one that has
// a delivery in progress.
func TestIdleDestinationsAreForgotten(t *testing.T) {
	t.Parallel()
	s := NewSlots()
	s.take("busy", 2)
	for i := range maxRemembered + 500 {
		name := fmt.Sprintf("receiver-%d", i)
		s.take(name, 1)
		s.learn(name, false, time.Now())
		s.giveBack(name, 1)
	}
	if n := len(s.destinations); n > maxRemembered+1 {
		t.Fatalf("%d destinations are remembered, want %d", n, maxRemembered)
	}
	if s.silentAt("receiver-0").IsZero() {
		t.Fatal("one of the first was forgotten")
	}
	s.take("another", 1)
	if s.giveBack("busy", 1); s.destinations["busy"] == nil {
		t.Fatal("one with a delivery in progress was forgotten")
	}
	if s.giveBack("busy", 1); s.destinations["busy"] != nil {
		t.Fatal("one too many is remembered")
	}
	s.giveBack("another", 1)
	if s.taken != 0 || s.silent != 0 {
		t.Fatalf("%d slots are taken in the end, %d for the silent", s.taken, s.silent)
	}
}
