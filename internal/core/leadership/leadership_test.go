package leadership

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// group is a Raft group that counts how often it is asked, and with what.
type group struct {
	mark  Mark
	lost  error
	asked atomic.Int32
	mu    sync.Mutex
	since []Mark
	// meet, when set, makes ConfirmLeadership wait until this many groups
	// are being asked at once.
	meet *sync.WaitGroup
}

func (g *group) LeadershipMark() Mark { return g.mark }

func (g *group) ConfirmLeadership(_ context.Context, since Mark) error {
	g.asked.Add(1)
	g.mu.Lock()
	g.since = append(g.since, since)
	g.mu.Unlock()
	if g.meet != nil {
		g.meet.Done()
		g.meet.Wait()
	}
	return g.lost
}

func leads(term, number uint64) *group {
	return &group{mark: Mark{Term: term, Number: number, Leads: true}}
}

func asked(groups ...*group) []int32 {
	out := make([]int32, len(groups))
	for i, g := range groups {
		out[i] = g.asked.Load()
	}
	return out
}

func equal(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAContextWithoutARequestNeedsNothing(t *testing.T) {
	ctx := context.Background()
	if From(ctx) != nil {
		t.Fatal("a plain context has a request")
	}
	if err := Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	var none *Request
	if err := none.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestARequestWithoutGroupsNeedsNothing(t *testing.T) {
	ctx, r := Begin(context.Background(), nil)
	if From(ctx) != r {
		t.Fatal("the context does not carry the request it began")
	}
	if err := Confirm(ctx); err != nil {
		t.Fatal(err)
	}
}

// A request that passed no gate may have read any store, so every group the
// node led when it came in is asked, with the moment it came in.
func TestARequestThatNamedNoGroupAsksEveryGroupTheNodeLed(t *testing.T) {
	a, b, follows := leads(3, 10), leads(5, 20), &group{}
	ctx, r := Begin(context.Background(), []Group{a, follows, b})
	a.mark.Number, b.mark.Number = 99, 99 // later moments are not the request's
	if err := r.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := asked(a, follows, b); !equal(got, []int32{1, 0, 1}) {
		t.Fatalf("asked %v, want the two groups the node led", got)
	}
	if a.since[0] != (Mark{Term: 3, Number: 10, Leads: true}) || b.since[0] != (Mark{Term: 5, Number: 20, Leads: true}) {
		t.Fatalf("asked since %v and %v, want since the request came in", a.since, b.since)
	}
}

// One that passed the gate of a group is decided from that group.
func TestARequestAsksTheGroupsItsGatesNoted(t *testing.T) {
	a, b := leads(3, 10), leads(5, 20)
	ctx, r := Begin(context.Background(), []Group{a, b})
	r.Note(b, Mark{Term: 5, Number: 25, Leads: true})
	if err := Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := asked(a, b); !equal(got, []int32{0, 1}) {
		t.Fatalf("asked %v, want the noted group alone", got)
	}
	// The same leadership: the moment the request came in stands.
	if b.since[0].Number != 20 {
		t.Fatalf("asked since %+v, want since the request came in", b.since[0])
	}
}

// A group the node did not lead when the request came in, or led in another
// term, was not there to be confirmed then. The moment of the gate counts.
func TestAGateOfALaterLeadershipSetsTheMoment(t *testing.T) {
	won, again := &group{}, leads(3, 10)
	ctx, r := Begin(context.Background(), []Group{won, again})
	r.Note(won, Mark{Term: 8, Number: 2, Leads: true})
	r.Note(again, Mark{Term: 4, Number: 1, Leads: true})
	if err := Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if won.since[0] != (Mark{Term: 8, Number: 2, Leads: true}) || again.since[0] != (Mark{Term: 4, Number: 1, Leads: true}) {
		t.Fatalf("asked since %v and %v, want the moments of the gates", won.since, again.since)
	}
}

// A store that the node was not told of at the start is asked all the same.
func TestAGroupTheRequestDidNotStartWithIsAsked(t *testing.T) {
	known, late := leads(3, 10), leads(1, 1)
	ctx, r := Begin(context.Background(), []Group{known})
	r.Note(late, late.mark)
	if err := Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := asked(known, late); !equal(got, []int32{0, 1}) {
		t.Fatalf("asked %v, want the group that was noted", got)
	}
}

func TestARefusedRequestStaysRefused(t *testing.T) {
	lost := errors.New("another node leads")
	a := leads(3, 10)
	a.lost = lost
	ctx, r := Begin(context.Background(), []Group{a})
	if err := r.Confirm(ctx); !errors.Is(err, lost) {
		t.Fatalf("a group that is lost: %v", err)
	}
	a.lost = nil
	if err := r.Confirm(ctx); !errors.Is(err, lost) {
		t.Fatalf("the request was refused and then confirmed: %v", err)
	}
	if got := a.asked.Load(); got != 1 {
		t.Fatalf("a refused request asked %d times, want once", got)
	}
}

// Several groups are asked at the same time, and one refusal is enough.
func TestSeveralGroupsAreAskedTogether(t *testing.T) {
	lost := errors.New("another node leads")
	a, b, c := leads(1, 1), leads(1, 1), leads(1, 1)
	b.lost = lost
	var together sync.WaitGroup
	together.Add(3)
	a.meet, b.meet, c.meet = &together, &together, &together
	ctx, r := Begin(context.Background(), []Group{a, b, c})
	if err := r.Confirm(ctx); !errors.Is(err, lost) {
		t.Fatalf("one of three groups is lost: %v", err)
	}
	if got := asked(a, b, c); !equal(got, []int32{1, 1, 1}) {
		t.Fatalf("asked %v, want every group once", got)
	}
}

// Many goroutines work on one request.
func TestOneRequestManyGoroutines(t *testing.T) {
	a, b := leads(1, 1), leads(1, 1)
	ctx, r := Begin(context.Background(), []Group{a, b})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if i%2 == 0 {
				r.Note(a, a.mark)
			}
			if err := Confirm(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if a.asked.Load() == 0 {
		t.Fatal("the noted group was never asked")
	}
}

// What a request has written stands. Nobody is asked about it, also not
// when it was refused a moment before the commit came through.
func TestAStoredAnswerNeedsNobody(t *testing.T) {
	lost := errors.New("another node leads")
	a := leads(3, 10)
	a.lost = lost
	ctx, r := Begin(context.Background(), []Group{a})
	r.Stored()
	if err := Confirm(ctx); err != nil {
		t.Fatalf("a request that stored its answer: %v", err)
	}
	if got := a.asked.Load(); got != 0 {
		t.Fatalf("a request that stored its answer asked %d times", got)
	}
	var none *Request
	none.Stored() // a store calls it for every context
}

// The items of a batch each have a part of the request: with the moments the
// batch came in, and with nothing else of the batch or of each other.
func TestAPartIsARequestOfItsOwn(t *testing.T) {
	lost := errors.New("another node leads")
	a, b := leads(3, 10), leads(5, 20)
	b.lost = lost
	whole, r := Begin(context.Background(), []Group{a, b})
	a.mark.Number, b.mark.Number = 99, 99 // a part reads no group again

	joined, _ := Part(whole)
	From(joined).Note(b, b.mark)
	if err := Confirm(joined); !errors.Is(err, lost) {
		t.Fatalf("an item that was read from the lost group: %v", err)
	}
	if b.since[0].Number != 20 {
		t.Fatalf("the part asked since %+v, want since the batch came in", b.since[0])
	}

	// The next item is written to the other group. Neither the refusal
	// beside it nor the group it did not touch has a say.
	written, part := Part(whole)
	part.Note(a, Mark{Term: 3, Number: 15, Leads: true})
	part.Stored()
	if err := Confirm(written); err != nil {
		t.Fatalf("an item that is in the store was refused: %v", err)
	}

	// One that only read the group that is there is confirmed by it.
	read, _ := Part(whole)
	From(read).Note(a, a.mark)
	if err := Confirm(read); err != nil {
		t.Fatalf("an item of the group that is there: %v", err)
	}
	if got := asked(a, b); !equal(got, []int32{1, 1}) {
		t.Fatalf("asked %v, want each group once", got)
	}
	// The batch itself has noted nothing and was refused nothing.
	if r.noted || r.refused != nil || r.stored {
		t.Fatalf("what the items did is on the batch: %+v", r)
	}

	plain, none := Part(context.Background())
	if none != nil || plain != context.Background() {
		t.Fatal("a context without a request has got a part")
	}
}
