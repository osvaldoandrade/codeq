package hold

import (
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

func TestGateHoldsUntilItOpens(t *testing.T) {
	var g Gate
	g.Wait() // an open gate lets everyone through

	g.Close()
	g.Close()
	done := make(chan struct{})
	for range 3 {
		go func() { g.Wait(); done <- struct{}{} }()
	}
	wait.Until(t, wait.DefaultTimeout, "three held goroutines", func() bool { return g.Waiting() == 3 })
	select {
	case <-done:
		t.Fatal("a closed gate let a goroutine through")
	default:
	}

	g.Open()
	g.Open()
	for range 3 {
		<-done
	}
	wait.Until(t, wait.DefaultTimeout, "an empty gate", func() bool { return g.Waiting() == 0 })
	g.Wait()
}
