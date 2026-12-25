//go:build chaos && unix

package chaos

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// environment is what a scenario takes from the machine it runs on: TCP
// connections and requests per second. A machine has a few tens of thousands
// of local ports for outgoing connections, and a closed connection keeps its
// port for up to a minute, so a harness that dials for every request can
// starve itself and everything else running there.
//
// Every HTTP client of the harness comes from here. Each keeps its
// connections alive, and every request waits its turn at one rate limit.
type environment struct {
	every time.Duration

	mu   sync.Mutex
	next time.Time

	// opened counts the TCP connections the harness's HTTP clients opened.
	opened atomic.Int64
	// exhausted counts the dials the operating system refused because it
	// had no local port left to give.
	exhausted atomic.Int64
}

func newEnvironment(requestsPerSecond int) *environment {
	e := &environment{}
	if requestsPerSecond > 0 {
		e.every = time.Second / time.Duration(requestsPerSecond)
	}
	return e
}

// throttle blocks until the caller may send one request: requests leave no
// closer together than the configured rate allows.
func (e *environment) throttle() {
	if e.every <= 0 {
		return
	}
	e.mu.Lock()
	now := time.Now()
	if e.next.Before(now) {
		e.next = now
	}
	turn := e.next
	e.next = turn.Add(e.every)
	e.mu.Unlock()
	time.Sleep(time.Until(turn))
}

// client returns an HTTP client for one goroutine. It reuses its
// connections: in a quiet run a client opens one connection per node and
// keeps it until the scenario ends.
func (e *environment) client() *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				if outOfPorts(err) {
					e.exhausted.Add(1)
				}
				return nil, err
			}
			e.opened.Add(1)
			return conn, nil
		},
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     5 * time.Minute,
	}}
}

// outOfPorts reports whether err is the operating system saying it has no
// local port left for a new connection or listener.
func outOfPorts(err error) bool {
	return errors.Is(err, syscall.EADDRNOTAVAIL)
}

const (
	// portProbe is how many connections must open at once for one probe
	// to pass.
	portProbe = 48
	// portCalm is how many probes in a row must pass, portPause apart,
	// before the machine counts as having ports again. Whoever used them
	// up tends to do so in bursts, and one probe between two bursts would
	// send the next attempt straight into the second.
	portCalm  = 5
	portPause = 1500 * time.Millisecond
	// portWait bounds the wait for that.
	portWait = 2 * time.Minute
)

// waitForPorts waits until the machine has handed out local ports for
// portCalm probes in a row, and reports whether it did within portWait.
func waitForPorts(t *testing.T) bool {
	t.Helper()
	started := time.Now()
	for calm := 0; calm < portCalm; {
		if time.Since(started) > portWait {
			return false
		}
		if portsAvailable() {
			calm++
		} else {
			calm = 0
		}
		time.Sleep(portPause)
	}
	t.Logf("environment: local ports are available again after %s", time.Since(started).Round(time.Second))
	return true
}

// portsAvailable opens portProbe connections to a listener of its own and
// reports whether all of them opened. The listening side closes first, so
// the probe's own ports are free again at once instead of lingering in
// TIME_WAIT.
func portsAvailable() bool {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, portProbe)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				close(accepted)
				return
			}
			accepted <- conn
		}
	}()
	ok := true
	var dialed []net.Conn
	for range portProbe {
		conn, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
		if err != nil {
			ok = false
			break
		}
		dialed = append(dialed, conn)
	}
	for range dialed {
		if conn, open := <-accepted; open {
			_ = conn.Close()
		}
	}
	for _, conn := range dialed {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = conn.Read(make([]byte, 1))
		_ = conn.Close()
	}
	return ok
}

func TestEnvironment_ThrottleSpacesRequests(t *testing.T) {
	env := newEnvironment(200)
	started := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				env.throttle()
			}
		}()
	}
	wg.Wait()
	// Forty requests at 200 per second leave over at least 39 intervals.
	if took := time.Since(started); took < 39*time.Second/200 {
		t.Fatalf("40 requests left in %s; the limit of 200 per second allows no less than %s", took, 39*time.Second/200)
	}
	unlimited := newEnvironment(0)
	started = time.Now()
	for range 1000 {
		unlimited.throttle()
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("a limit of 0 throttled 1000 requests for %s", took)
	}
}

func TestEnvironment_ClientCountsConnectionsAndReusesThem(t *testing.T) {
	var served atomic.Int64
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		_, _ = w.Write([]byte("ok"))
	}), ReadHeaderTimeout: time.Second}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	env := newEnvironment(0)
	client := &api{env: env, http: env.client()}
	defer client.close()
	for range 25 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+l.Addr().String()+"/", nil)
		resp, err := client.http.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		cancel()
	}
	if served.Load() != 25 || env.opened.Load() != 1 {
		t.Fatalf("25 requests were served over %d connections, want 1", env.opened.Load())
	}
}

func TestOutOfPorts(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.EADDRNOTAVAIL}}
	if !outOfPorts(refused) {
		t.Fatal("EADDRNOTAVAIL inside a dial error is not recognized")
	}
	if got := transportReason(refused); got != "environment: out of ephemeral ports" {
		t.Fatalf("transportReason = %q", got)
	}
	down := &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	if outOfPorts(down) || outOfPorts(nil) {
		t.Fatal("a refused connection counts as a lack of ports")
	}
	if got := transportReason(down); got != "connection refused" {
		t.Fatalf("transportReason = %q", got)
	}
}
