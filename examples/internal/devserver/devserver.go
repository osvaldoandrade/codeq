// Package devserver runs a codeQ server in the process of a test, with the settings that
// the quick start of the README has. It needs only the public packages, so the tests of
// another module can do the same.
package devserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/server"
)

// Token is the one token that the server knows. It is that of a producer who may do
// everything, and that of a worker.
const Token = "dev-token"

const (
	producer = `{"token":"dev-token","subject":"producer-dev","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`
	worker   = `{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`
)

// Start runs a server until the end of the test and returns the URL of its HTTP API. The
// server listens on loopback only: nobody but the test has to reach it.
func Start(t *testing.T) (url string) {
	t.Helper()
	for name, value := range map[string]string{
		"CODEQ_CONFIG_PATH":      "",
		"CODEQ_ENV":              "dev",
		"BIND_ADDR":              "127.0.0.1",
		"LOG_LEVEL":              "error",
		"PERSISTENCE_CONFIG":     fmt.Sprintf(`{"path":%q}`, t.TempDir()),
		"PRODUCER_AUTH_PROVIDER": "static",
		"PRODUCER_AUTH_CONFIG":   producer,
		"WORKER_AUTH_PROVIDER":   "static",
		"WORKER_AUTH_CONFIG":     worker,
	} {
		t.Setenv(name, value)
	}
	for range 5 {
		port, err := freePort()
		if err == nil {
			t.Setenv("PORT", strconv.Itoa(port))
			url = fmt.Sprintf("http://127.0.0.1:%d", port)
			err = run(t, url)
		}
		if err == nil {
			return url
		}
		if !errors.Is(err, syscall.EADDRINUSE) { // somebody else was faster
			t.Fatal(err)
		}
	}
	t.Fatal("there is no free port for the server")
	return ""
}

// freePort returns a port that nobody listens on.
func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	return listener.Addr().(*net.TCPAddr).Port, listener.Close()
}

// run starts the server and returns when it is ready, or why it has ended.
func run(t *testing.T, url string) error {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- server.Run(ctx) }()
	for !ready(ctx, url) {
		select {
		case err := <-ended:
			stop()
			return fmt.Errorf("the server has ended: %w", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("the server ends with %v", err)
		}
	})
	return nil
}

func ready(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/readyz", http.NoBody)
	if err != nil {
		return false
	}
	answer, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer answer.Body.Close()
	return answer.StatusCode == http.StatusOK
}
