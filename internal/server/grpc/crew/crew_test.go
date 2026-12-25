package crew

import (
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// TestABusyCrewMakesItsCallerWait: with as many messages in work as the limit
// allows, the next one begins when one of them is done.
func TestABusyCrewMakesItsCallerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit, messages = 3, 10
		c := New(limit)
		var begun atomic.Int64
		one := make(chan struct{})
		go func() {
			for range messages {
				c.Do(func() { begun.Add(1); <-one })
			}
		}()
		for done := range messages - limit + 1 {
			synctest.Wait()
			if got := begun.Load(); got != int64(limit+done) {
				t.Fatalf("%d messages have begun after %d were done, want %d", got, done, limit+done)
			}
			one <- struct{}{}
		}
		close(one)
		c.Wait()
	})
}

func TestACrewWithoutALimitMakesNobodyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(0)
		done := make(chan struct{})
		for range 5000 {
			c.Do(func() { <-done })
		}
		close(done)
		c.Wait()
	})
}

// TestTheLastToBecomeIdleWorksNext: so the goroutines that only a burst needed
// stay idle, with a stack that the garbage collector can shrink.
func TestTheLastToBecomeIdleWorksNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(5)
		one := make(chan struct{})
		for range 3 {
			c.Do(func() { <-one })
		}
		for range 3 {
			one <- struct{}{}
			synctest.Wait()
		}
		idle := slices.Clone(c.idle)
		if len(idle) != 3 {
			t.Fatalf("%d idle goroutines after a burst of 3", len(idle))
		}
		for range 10 {
			c.Do(func() { <-one })
			synctest.Wait()
			if !slices.Equal(c.idle, idle[:2]) {
				t.Fatal("the message went to another goroutine than the last one that was busy")
			}
			one <- struct{}{}
			synctest.Wait()
		}
		if !slices.Equal(c.idle, idle) {
			t.Fatalf("%d goroutines after one message at a time, want the 3 of before", len(c.idle))
		}
		c.Wait()
	})
}

// TestWaitIsOverWhenTheWorkIsDone: and no goroutine is left, which would fail the
// test at the end of its bubble.
func TestWaitIsOverWhenTheWorkIsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(2)
		done := make(chan struct{})
		c.Do(func() { <-done })
		c.Do(func() {})
		var waited atomic.Bool
		go func() { c.Wait(); waited.Store(true) }()
		synctest.Wait()
		if waited.Load() {
			t.Fatal("Wait returned with a message in work")
		}
		close(done)
		synctest.Wait()
		if !waited.Load() {
			t.Fatal("Wait did not return after the last message")
		}
	})
}
