//go:build unix

package server

import (
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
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

// Whoever does not want to wait for the requests in flight sends a second signal.
func TestASecondSignalEndsEveryWait(t *testing.T) {
	signalMe := func() {
		t.Helper()
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	worker := waitingWorker()
	r := start(t, WithConfig(testConfig(t)), WithWorkerValidator(worker))
	answered := r.stuckRequest(t, "w")
	worker.reached(t)
	signalMe()
	wait.Until(t, wait.DefaultTimeout, "the server to accept no more connections", func() bool {
		return refusesConnections(fmt.Sprintf("127.0.0.1:%d", r.port))
	})
	select {
	case err := <-r.done:
		t.Fatalf("Run returned %v with a request in flight", err)
	default:
	}
	again := time.Now()
	signalMe()
	if err := r.wait(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if took := time.Since(again); took > 5*time.Second {
		t.Errorf("it took %s after the second signal", took)
	}
	expectCut(t, answered)
}
