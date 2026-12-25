package chaos

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// quiet is how long a test watches a stalled link to see that nothing gets
// through. Anything the proxy let through would arrive within a millisecond.
const quiet = 150 * time.Millisecond

// echoTarget is a TCP server that echoes what it reads and keeps a copy.
type echoTarget struct {
	listener net.Listener
	accepted atomic.Int64

	mu   sync.Mutex
	seen []byte
}

func startEcho(t *testing.T) *echoTarget {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	e := &echoTarget{listener: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			e.accepted.Add(1)
			go e.serve(conn)
		}
	}()
	return e
}

func (e *echoTarget) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	buf := make([]byte, 1024)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			e.mu.Lock()
			e.seen = append(e.seen, buf[:n]...)
			e.mu.Unlock()
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (e *echoTarget) received() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return string(e.seen)
}

func startProxy(t *testing.T, target string) *Proxy {
	t.Helper()
	p, err := NewProxy(target)
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func dialProxy(t *testing.T, p *Proxy) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", p.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func send(t *testing.T, conn net.Conn, s string) {
	t.Helper()
	if _, err := conn.Write([]byte(s)); err != nil {
		t.Fatalf("write %q: %v", s, err)
	}
}

// expect reads exactly len(want) bytes within five seconds.
func expect(t *testing.T, conn net.Conn, want string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read %q: %v (got %q)", want, err, got)
	}
	if string(got) != want {
		t.Fatalf("read %q, want %q", got, want)
	}
}

// expectNothing watches conn for the quiet period and fails if a byte arrives.
func expectNothing(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(quiet))
	var one [1]byte
	if n, err := conn.Read(one[:]); n > 0 || err == nil {
		t.Fatalf("a byte (%q) crossed a blocked direction", one[:n])
	}
}

func TestProxy_RelaysBothWays(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	if p.Target() != echo.listener.Addr().String() {
		t.Fatalf("Target() = %q", p.Target())
	}
	conn := dialProxy(t, p)
	send(t, conn, "ping")
	expect(t, conn, "ping")
	// A byte is counted once it is written, which the reader of that byte
	// can be ahead of.
	wait.Until(t, 5*time.Second, "four bytes to be counted each way", func() bool {
		got := p.Stats()
		return got.Up == 4 && got.Down == 4
	})
	if got := p.Stats(); got.Accepted != 1 || got.Dialed != 1 {
		t.Fatalf("Stats() = %+v, want one connection", got)
	}
}

// One accepted connection is one connection to the target for as long as it
// lives, however many requests travel on it.
func TestProxy_OneTargetConnectionPerAcceptedConnection(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	for range 50 {
		send(t, conn, "request")
		expect(t, conn, "request")
	}
	if got := p.Stats(); got.Accepted != 1 || got.Dialed != 1 || echo.accepted.Load() != 1 {
		t.Fatalf("fifty requests on one connection: Stats() = %+v, target accepted %d", got, echo.accepted.Load())
	}
}

// A dial the operating system refuses for lack of a local port is counted
// apart: it says the machine is out of ports, not that the target is down.
func TestProxy_CountsDialsRefusedForLackOfPorts(t *testing.T) {
	p, err := newProxy("127.0.0.1:1", func(string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL)}
	})
	if err != nil {
		t.Fatalf("newProxy: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	conn := dialProxy(t, p)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var one [1]byte
	if _, err := conn.Read(one[:]); err == nil {
		t.Fatal("read succeeded although the proxy could not reach the target")
	}
	wait.Until(t, 5*time.Second, "the refused dial to be counted", func() bool { return p.Stats().PortsExhausted == 1 })
	if got := p.Stats(); got.Dialed != 0 {
		t.Fatalf("Stats() = %+v, want no connection to the target", got)
	}
}

// A cut stalls a stream and never loses or reorders bytes: what was sent
// while the direction was blocked arrives, in order, once it is unblocked.
func TestProxy_BlockUpHoldsBytesInOrder(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	send(t, conn, "a")
	expect(t, conn, "a")

	p.Block(Up)
	if !p.Blocked(Up) || p.Blocked(Down) {
		t.Fatal("Blocked does not report the cut direction")
	}
	send(t, conn, "b")
	send(t, conn, "c")
	expectNothing(t, conn)
	if got := echo.received(); got != "a" {
		t.Fatalf("the target received %q through a blocked direction", got)
	}

	p.Unblock(Up)
	expect(t, conn, "bc")
	if got := echo.received(); got != "abc" {
		t.Fatalf("the target received %q, want the stream intact", got)
	}
}

// With the direction towards the target cut, the proxy does not even open a
// connection to it: a partition lets no packet through, not the first one.
func TestProxy_BlockUpBeforeConnectKeepsTargetUntouched(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	p.Block(Up)
	conn := dialProxy(t, p)
	send(t, conn, "x")
	expectNothing(t, conn)
	if n := echo.accepted.Load(); n != 0 {
		t.Fatalf("the target accepted %d connections through a cut link", n)
	}
	p.Unblock(Up)
	expect(t, conn, "x")
}

// The other half of a one-way cut: requests reach the target and are acted
// on, while the answers are held.
func TestProxy_BlockDownDeliversRequestsAndHoldsAnswers(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	p.Block(Down)
	send(t, conn, "request")
	wait.Until(t, 5*time.Second, "the request to reach the target", func() bool { return echo.received() == "request" })
	expectNothing(t, conn)
	p.Unblock(Down)
	expect(t, conn, "request")
}

// A delayed direction keeps its throughput: thirty writes one after another
// all arrive about one delay later, not thirty delays later.
func TestProxy_LatencyDelaysWithoutThrottling(t *testing.T) {
	const delay = 100 * time.Millisecond
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	send(t, conn, "w")
	expect(t, conn, "w")

	p.SetLatency(Up, delay)
	start := time.Now()
	for range 30 {
		send(t, conn, "z")
	}
	expect(t, conn, "z")
	if first := time.Since(start); first < delay {
		t.Fatalf("the first byte arrived after %s, sooner than the %s delay", first, delay)
	}
	expect(t, conn, "zzzzzzzzzzzzzzzzzzzzzzzzzzzzz")
	if all := time.Since(start); all > 20*delay {
		t.Fatalf("thirty writes took %s: the delay was applied one write at a time", all)
	}
}

func TestProxy_HealClearsCutsAndDelays(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	p.Block(Up)
	p.Block(Down)
	send(t, conn, "held")
	expectNothing(t, conn)
	// Nothing has come back from the target yet, so this delay would apply
	// to the whole answer if Heal left it in place.
	p.SetLatency(Down, time.Hour)
	p.Heal()
	if p.Blocked(Up) || p.Blocked(Down) {
		t.Fatal("Heal left a direction blocked")
	}
	expect(t, conn, "held")
}

func TestProxy_BlockAndUnblockAreIdempotent(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	p.Unblock(Up)
	p.Block(Up)
	p.Block(Up)
	p.Unblock(Up)
	p.Unblock(Up)
	conn := dialProxy(t, p)
	send(t, conn, "ok")
	expect(t, conn, "ok")
}

func TestProxy_TargetDownClosesTheConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	p := startProxy(t, dead)
	conn := dialProxy(t, p)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var one [1]byte
	if _, err := conn.Read(one[:]); err == nil {
		t.Fatal("read succeeded although the target is down")
	}
}

func TestProxy_CloseCutsConnectionsAndStopsListening(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	send(t, conn, "a")
	expect(t, conn, "a")
	stalled := dialProxy(t, p)
	p.Block(Up)
	send(t, stalled, "never")

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	for _, c := range []net.Conn{conn, stalled} {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var one [1]byte
		if _, err := c.Read(one[:]); err == nil {
			t.Fatal("a relayed connection survived Close")
		}
	}
	if c, err := net.DialTimeout("tcp", p.Addr(), time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the proxy still accepts after Close")
	}
}

// When the side that dialed gives up on a stalled link, the relay ends and
// the bytes it held are dropped with it.
func TestProxy_ClientCloseEndsTheRelay(t *testing.T) {
	echo := startEcho(t)
	p := startProxy(t, echo.listener.Addr().String())
	conn := dialProxy(t, p)
	send(t, conn, "a")
	expect(t, conn, "a")
	p.Block(Down)
	send(t, conn, "b")
	wait.Until(t, 5*time.Second, "the request to reach the target", func() bool { return echo.received() == "ab" })
	_ = conn.Close()
	wait.Until(t, 5*time.Second, "the relay to end", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.relays) == 0
	})
	wait.Until(t, 5*time.Second, "the first answer, and only that, to be counted", func() bool { return p.Stats().Down == 1 })
}
