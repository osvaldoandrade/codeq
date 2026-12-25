//go:build unix

package server

import (
	"fmt"
	"syscall"
	"testing"
)

func TestRunStopsOnSIGINTAndSIGTERM(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			r := start(t, WithConfig(testConfig(t)))
			r.createTask(t, producerToken)
			// Run catches the signal before it serves, so this process
			// survives sending it to itself.
			if err := syscall.Kill(syscall.Getpid(), sig); err != nil {
				t.Fatalf("send %s: %v", sig, err)
			}
			if err := r.wait(t); err != nil {
				t.Fatalf("Run returned %v after %s, want nil", err, sig)
			}
			if !refusesConnections(fmt.Sprintf("127.0.0.1:%d", r.port)) {
				t.Errorf("port %d still accepts connections after %s", r.port, sig)
			}
		})
	}
}
