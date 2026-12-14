// Package wait replaces fixed sleeps in tests with bounded polling: a test
// states the condition it needs and fails with a named timeout when the
// condition never holds.
package wait

import (
	"net"
	"testing"
	"time"
)

// DefaultTimeout bounds a wait when the caller has no reason to pick another.
const DefaultTimeout = 10 * time.Second

const pollInterval = 10 * time.Millisecond

// Until polls cond until it reports true and fails the test when timeout
// elapses first. what names the condition in the failure message.
func Until(tb testing.TB, timeout time.Duration, what string, cond func() bool) {
	tb.Helper()
	if !Poll(timeout, cond) {
		tb.Fatalf("timed out after %s waiting for %s", timeout, what)
	}
}

// Poll reports whether cond became true within timeout. cond is evaluated at
// least once, and once more after the deadline so a slow first evaluation
// cannot produce a false timeout.
func Poll(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(pollInterval)
	}
}

// Listening waits until every addr accepts a TCP connection. It replaces
// "sleep and hope the listener is up" after starting a server in a goroutine.
func Listening(tb testing.TB, addrs ...string) {
	tb.Helper()
	for _, addr := range addrs {
		Until(tb, DefaultTimeout, "listener on "+addr, func() bool {
			conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		})
	}
}
