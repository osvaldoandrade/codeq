package goroutines_test

import (
	"runtime"
	"sync"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/goroutines"
)

// TestTheOnesThatHaveEndedDoNotCount: nor while a collection is going on.
func TestTheOnesThatHaveEndedDoNotCount(t *testing.T) {
	before := goroutines.Count()
	for range 20 {
		var ended sync.WaitGroup
		stop := make(chan struct{})
		for range 1000 {
			ended.Go(func() { <-stop })
		}
		if n := goroutines.Count() - before; n < 1000 {
			t.Fatalf("%d goroutines, want 1000", n)
		}
		close(stop)
		ended.Wait()
		collected := make(chan struct{})
		go func() {
			runtime.GC()
			close(collected)
		}()
		for collecting := true; collecting; {
			if n := goroutines.Count() - before; n > 50 {
				t.Fatalf("%d goroutines more than before, and all of them have ended", n)
			}
			select {
			case <-collected:
				collecting = false
			default:
			}
		}
	}
}
