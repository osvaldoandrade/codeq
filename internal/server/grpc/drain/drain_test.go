package drain

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const grace = 15 * time.Second

// A closed gate lets nothing in, and says when all that was in it has left.
func TestAGateClosesBehindTheLastOne(t *testing.T) {
	g := NewGate()
	var inside atomic.Int64
	var visits sync.WaitGroup
	refused := make(chan struct{})
	for range 8 {
		visits.Go(func() {
			for g.Enter() {
				inside.Add(1)
				inside.Add(-1)
				g.Leave()
			}
		})
	}
	go func() { visits.Wait(); close(refused) }()
	for g.Entered() < 1000 {
		time.Sleep(time.Millisecond)
	}
	<-g.Close()
	if n := inside.Load(); n != 0 || !g.Empty() {
		t.Errorf("%d were in the gate when it said that all had left", n)
	}
	<-refused
	if g.Enter() {
		t.Error("a closed gate let somebody in")
	}

	empty := NewGate()
	if !empty.Enter() || empty.closeEmpty() || empty.Empty() {
		t.Error("a gate with somebody in it counts as empty")
	}
	if empty.Leave(); !empty.closeEmpty() || empty.Enter() || !empty.Empty() {
		t.Error("an empty gate does not close")
	}
	<-NewGate().Close() // nobody was ever in this one
}

func TestANoticeReachesTheStreamsOfItsTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		given := func(c *Call) bool {
			select {
			case <-c.Given():
				return true
			default:
				return false
			}
		}
		n := NewNotice()
		before, leave := n.Join()
		if given(before) {
			t.Fatal("a stream has to end without a notice")
		}
		n.Give(time.Now().Add(1500 * time.Millisecond))
		n.Give(time.Now().Add(time.Hour)) // the first one counts
		after, leaveToo := n.Join()
		if !given(before) || !given(after) || before.GraceSeconds() != 2 {
			t.Errorf("the notice came to the stream that was open: %v, to the next one: %v, with %d s", given(before), given(after), before.GraceSeconds())
		}
		time.Sleep(2 * time.Second)
		if s := before.GraceSeconds(); s != 0 {
			t.Errorf("a stream has %d s left after its time", s)
		}
		n.Renew()
		later, _ := n.Join()
		if given(later) || !given(after) {
			t.Error("a renewed notice counts for the streams before it, and for no later one")
		}
		n.Renew() // nobody has been told to end since the last one
		if n.Give(time.Now()); !given(later) {
			t.Error("the notice did not come to a stream that was open when another one was renewed")
		}
		if open, _ := n.Streams(); open != 3 {
			t.Errorf("%d streams are open, want 3", open)
		}
		leave()
		leaveToo()
		if open, _ := n.Streams(); open != 1 {
			t.Errorf("%d streams are open, want 1", open)
		}

		var none *Notice
		none.Give(time.Now())
		if call, leave := none.Join(); given(call) {
			t.Error("a stream has to end without a Notice")
		} else {
			leave()
		}
	})
}

// A stream lasts until its client closes it. The server ends it when nobody has anything
// left to say, and in any case when the time is over.
func TestWhenAStreamEnds(t *testing.T) {
	gone := errors.New("the client is gone")
	never, always := func(time.Duration) bool { return false }, func(time.Duration) bool { return true }
	cases := []struct {
		name string
		// messages come one every so often until the client falls silent, and each
		// takes the server a while.
		every, takes, silent time.Duration
		owes                 func(at time.Duration) bool
		closes               time.Duration // 0 is never
		with                 error
		// The server looks every tenth of a second whether the client is silent.
		ends       [2]time.Duration
		want       error
		unfinished int64
	}{
		{name: "silent", owes: never, ends: [2]time.Duration{time.Second, 1200 * time.Millisecond}, want: ErrEnded},
		{name: "the client closes it", owes: always, closes: 3 * time.Second, ends: [2]time.Duration{3 * time.Second, 3 * time.Second}},
		{name: "the client is gone", owes: always, closes: 3 * time.Second, with: gone, ends: [2]time.Duration{3 * time.Second, 3 * time.Second}, want: gone},
		{name: "a task is in progress", owes: func(at time.Duration) bool { return at < 4*time.Second }, ends: [2]time.Duration{4 * time.Second, 4200 * time.Millisecond}, want: ErrEnded},
		{name: "a task that never ends", owes: always, ends: [2]time.Duration{grace, grace}, want: ErrEnded, unfinished: 1},
		{name: "it goes on for a while", every: 300 * time.Millisecond, silent: 5 * time.Second, owes: never, ends: [2]time.Duration{5700 * time.Millisecond, 6200 * time.Millisecond}, want: ErrEnded},
		{name: "it goes on and on", every: 300 * time.Millisecond, silent: time.Hour, owes: never, ends: [2]time.Duration{grace, grace}, want: ErrEnded, unfinished: 1},
		{name: "an answer takes long", every: 300 * time.Millisecond, takes: 7 * time.Second, silent: 500 * time.Millisecond, owes: never, ends: [2]time.Duration{8200 * time.Millisecond, 8500 * time.Millisecond}, want: ErrEnded},
		{name: "an answer takes too long", every: 300 * time.Millisecond, takes: 20 * time.Second, silent: 500 * time.Millisecond, owes: never, ends: [2]time.Duration{20300 * time.Millisecond, 20300 * time.Millisecond}, want: ErrEnded, unfinished: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began, notice, messages, received := time.Now(), NewNotice(), NewGate(), make(chan error, 1)
				call, _ := notice.Join()
				notice.Give(began.Add(grace))
				taken, answered := 0, atomic.Int64{}
				var client sync.WaitGroup
				if tc.every > 0 {
					client.Go(func() {
						for time.Sleep(tc.every); time.Since(began) < tc.silent && messages.Enter(); time.Sleep(tc.every) {
							taken++
							go func() { time.Sleep(tc.takes); answered.Add(1); messages.Leave() }()
						}
					})
				}
				if tc.closes > 0 {
					time.AfterFunc(tc.closes, func() { received <- tc.with })
				}
				err := call.Await(received, messages, func() bool { return tc.owes(time.Since(began)) })
				if took := time.Since(began); took < tc.ends[0] || took > tc.ends[1] || !errors.Is(err, tc.want) {
					t.Errorf("ended after %s with %v, want %s to %s with %v", took, err, tc.ends[0], tc.ends[1], tc.want)
				}
				client.Wait()
				if errors.Is(err, ErrEnded) && (int64(taken) != answered.Load() || messages.Enter()) {
					t.Errorf("%d of %d messages had their answer, or the server took another one", answered.Load(), taken)
				}
				if _, unfinished := notice.Streams(); unfinished != tc.unfinished {
					t.Errorf("%d streams count as unfinished, want %d", unfinished, tc.unfinished)
				}
			})
		})
	}
	if status.Code(ErrEnded) != codes.Unavailable {
		t.Error("a client does not see from the status that it has to connect again")
	}
}
