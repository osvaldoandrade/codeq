package wait

import (
	"net"
	"testing"
	"time"
)

func TestPollReturnsAsSoonAsConditionHolds(t *testing.T) {
	t.Parallel()
	calls := 0
	start := time.Now()
	if !Poll(time.Minute, func() bool { calls++; return calls == 3 }) {
		t.Fatal("Poll reported a timeout for a condition that became true")
	}
	if calls != 3 {
		t.Fatalf("cond evaluated %d times, want 3", calls)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Poll took %s; it must not wait out the timeout", elapsed)
	}
}

func TestPollTimesOutAndStillEvaluatesOnce(t *testing.T) {
	t.Parallel()
	calls := 0
	if Poll(0, func() bool { calls++; return false }) {
		t.Fatal("Poll reported success for a condition that never held")
	}
	if calls != 1 {
		t.Fatalf("cond evaluated %d times with a zero timeout, want 1", calls)
	}
}

func TestListeningReturnsOnceTheListenerAccepts(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	Listening(t, listener.Addr().String())
}
