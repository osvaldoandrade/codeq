package raft

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
)

// loopbackPatience is how long a test gives the loopback interface for a connection, or
// for bytes that are on their way. Both are there at once. A runner that stands still for
// a moment needs more than the second that these tests had, and this much only ends a
// test that hangs.
const loopbackPatience = time.Minute

// TestMux_TwoGroupsRouteIndependently is the core mux property:
// two RegisterGroup calls on the same MuxAcceptor receive only the
// connections destined for THEIR groupID. Cross-group leaks would
// break raft (a request meant for group 0 applied on group 1 = wrong
// FSM, wrong log, divergence).
func TestMux_TwoGroupsRouteIndependently(t *testing.T) {
	acc, err := NewMuxAcceptor("127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("acceptor: %v", err)
	}
	t.Cleanup(func() { _ = acc.Close() })

	g0, err := acc.RegisterGroup(0)
	if err != nil {
		t.Fatalf("register 0: %v", err)
	}
	g1, err := acc.RegisterGroup(1)
	if err != nil {
		t.Fatalf("register 1: %v", err)
	}

	target := hraft.ServerAddress(acc.Addr().String())

	// Dial each group; on the other side, Accept should yield the
	// matching connection. Sequence the dials so accept order is
	// deterministic (per-group queues remain independent regardless).
	c0Out, err := g0.Dial(target, loopbackPatience)
	if err != nil {
		t.Fatalf("dial g0: %v", err)
	}
	c0In, err := g0.Accept()
	if err != nil {
		t.Fatalf("accept g0: %v", err)
	}

	c1Out, err := g1.Dial(target, loopbackPatience)
	if err != nil {
		t.Fatalf("dial g1: %v", err)
	}
	c1In, err := g1.Accept()
	if err != nil {
		t.Fatalf("accept g1: %v", err)
	}

	// Send distinct bytes on each side and verify they land on the
	// peer-side accept of the same group.
	if err := writeAndExpect(c0Out, c0In, []byte("group-zero-msg")); err != nil {
		t.Errorf("g0 round-trip: %v", err)
	}
	if err := writeAndExpect(c1Out, c1In, []byte("group-one-msg")); err != nil {
		t.Errorf("g1 round-trip: %v", err)
	}

	_ = c0Out.Close()
	_ = c0In.Close()
	_ = c1Out.Close()
	_ = c1In.Close()
}

func TestMux_DuplicateRegistrationErrors(t *testing.T) {
	acc, err := NewMuxAcceptor("127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("acceptor: %v", err)
	}
	t.Cleanup(func() { _ = acc.Close() })

	if _, err := acc.RegisterGroup(7); err != nil {
		t.Fatalf("first register: %v", err)
	}
	if _, err := acc.RegisterGroup(7); err == nil {
		t.Error("duplicate register: want error, got nil")
	}
}

// TestMux_UnknownGroupClosesConn: a connection for a group that the acceptor does not
// have is closed, and nothing is sent on it before.
//
// The connection is in memory and the test in a bubble. A read with a deadline passed
// here before, whether the acceptor had closed the connection or had only said nothing
// for half a second. Now the read ends when the connection does, and a connection that
// stays open ends the test as a deadlock.
func TestMux_UnknownGroupClosesConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		port := scripted.Listen()
		acc := newMuxAcceptor(port, nil, nil, nil)
		go acc.acceptLoop()
		defer acc.Close()
		if _, err := acc.RegisterGroup(0); err != nil {
			t.Fatalf("register: %v", err)
		}

		conn, err := port.DialContext(t.Context())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		// Group 99, as a peer with another number of shards would name it.
		if _, err := conn.Write([]byte{0x00, 0x00, 0x00, 0x63}); err != nil {
			t.Fatalf("write groupID: %v", err)
		}
		began := time.Now()
		if n, err := conn.Read(make([]byte, 4)); n != 0 || !errors.Is(err, io.EOF) {
			t.Errorf("read %d bytes and %v from a connection for a group that is not there, want its end", n, err)
		}
		if took := time.Since(began); took != 0 {
			t.Errorf("the connection was closed after %s, want at once", took)
		}
	})
}

// TestMux_AcceptUnblocksOnClose: an Accept that waits for a connection ends when the
// acceptor closes.
//
// In a bubble the test knows that the Accept waits before it closes the acceptor, where
// it slept for 20 ms and hoped before. And no clock bounds the end of the Accept: one
// that goes on waiting ends the test as a deadlock.
func TestMux_AcceptUnblocksOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acc := newMuxAcceptor(scripted.Listen(), nil, nil, nil)
		go acc.acceptLoop()
		g, err := acc.RegisterGroup(0)
		if err != nil {
			t.Fatalf("register: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := g.Accept()
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Accept returned %v with no connection, before the acceptor was closed", err)
		default:
		}
		_ = acc.Close()
		if err := <-done; err == nil {
			t.Error("Accept after Close: want error, got nil")
		}
	})
}

// TestMux_ConcurrentTraffic verifies a barrage of concurrent dials on
// two groups all reach the right side without crossover. Each
// goroutine sends a tagged bytes; the receiver asserts the tag
// matches its group.
func TestMux_ConcurrentTraffic(t *testing.T) {
	acc, err := NewMuxAcceptor("127.0.0.1:0", nil)
	if err != nil {
		t.Fatalf("acceptor: %v", err)
	}
	t.Cleanup(func() { _ = acc.Close() })

	g0, _ := acc.RegisterGroup(0)
	g1, _ := acc.RegisterGroup(1)
	target := hraft.ServerAddress(acc.Addr().String())

	const perGroup = 10
	var wg sync.WaitGroup

	// Accept loops: pull `perGroup` connections, read a tag byte, and
	// fail if it doesn't match the expected group tag.
	acceptLoop := func(layer hraft.StreamLayer, want byte) {
		defer wg.Done()
		for range perGroup {
			conn, err := layer.Accept()
			if err != nil {
				t.Errorf("accept: %v", err)
				return
			}
			tag := make([]byte, 1)
			if _, err := io.ReadFull(conn, tag); err != nil {
				t.Errorf("read tag: %v", err)
			}
			if tag[0] != want {
				t.Errorf("group tag mismatch: want %d, got %d", want, tag[0])
			}
			_ = conn.Close()
		}
	}
	wg.Add(2)
	go acceptLoop(g0, 0)
	go acceptLoop(g1, 1)

	// Dialers.
	dialLoop := func(layer hraft.StreamLayer, tag byte) {
		defer wg.Done()
		for range perGroup {
			conn, err := layer.Dial(target, loopbackPatience)
			if err != nil {
				t.Errorf("dial: %v", err)
				return
			}
			if _, err := conn.Write([]byte{tag}); err != nil {
				t.Errorf("write tag: %v", err)
			}
			_ = conn.Close()
		}
	}
	wg.Add(2)
	go dialLoop(g0, 0)
	go dialLoop(g1, 1)

	wg.Wait()
}

// writeAndExpect writes payload to w and verifies r reads it.
// Returns the first mismatch / IO error.
func writeAndExpect(w net.Conn, r net.Conn, payload []byte) error {
	_, err := w.Write(payload)
	if err != nil {
		return err
	}
	got := make([]byte, len(payload))
	_ = r.SetReadDeadline(time.Now().Add(loopbackPatience))
	if _, err := io.ReadFull(r, got); err != nil {
		return err
	}
	_ = r.SetReadDeadline(time.Time{})
	if !bytes.Equal(got, payload) {
		return errors.New("payload mismatch: got " + string(got))
	}
	return nil
}

// crampedPort is a port of a process that has too many files open now and then. Before it
// takes a connection it fails as often as fails says. tries has the time of every try.
type crampedPort struct {
	*scripted.Listener
	mu    sync.Mutex
	fails []int
	tries []time.Time
}

func (p *crampedPort) Accept() (net.Conn, error) {
	if p.isCramped() {
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return p.Listener.Accept()
}

func (p *crampedPort) isCramped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tries = append(p.tries, time.Now())
	if len(p.fails) == 0 {
		return false
	}
	if p.fails[0] == 0 {
		p.fails = p.fails[1:]
		return false
	}
	p.fails[0]--
	return true
}

// pauses returns the time between each try and the next one.
func (p *crampedPort) pauses() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	pauses := make([]time.Duration, len(p.tries)-1)
	for i := range pauses {
		pauses[i] = p.tries[i+1].Sub(p.tries[i])
	}
	return pauses
}

func TestAPortThatCannotAcceptPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		port := &crampedPort{Listener: scripted.Listen(), fails: []int{10, 2}}
		var out logged
		acceptor := newMuxAcceptor(port, nil, nil, out.logger(slog.LevelInfo))
		group, err := acceptor.RegisterGroup(3)
		if err != nil {
			t.Fatal(err)
		}
		go acceptor.acceptLoop()
		defer acceptor.Close()

		for range 2 {
			conn, err := port.DialContext(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Write([]byte{0, 0, 0, 3}); err != nil {
				t.Fatal(err)
			}
			if _, err := group.Accept(); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()

		const ms = time.Millisecond
		want := []time.Duration{
			5 * ms, 10 * ms, 20 * ms, 40 * ms, 80 * ms, 160 * ms, 320 * ms, 640 * ms, time.Second, time.Second,
			0, // The first connection has arrived, and the pauses begin anew.
			5 * ms, 10 * ms,
			0, // So has the second.
		}
		if got := port.pauses(); !slices.Equal(got, want) {
			t.Errorf("the pauses are\n%v, want\n%v", got, want)
		}
		line := `{"level":"WARN","msg":"raft: cannot accept a connection, trying again until it works","shard":3,"err":"accept: too many open files"}`
		if got := out.all(); !slices.Equal(got, []string{line, line}) {
			t.Errorf("the log has\n%s\nwant one line for each row of errors:\n%s", strings.Join(got, "\n"), line)
		}
	})
}

func TestAPauseEndsWithThePort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		port := &crampedPort{Listener: scripted.Listen(), fails: []int{1000}}
		acceptor := newMuxAcceptor(port, nil, nil, nil)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			acceptor.acceptLoop()
		}()
		time.Sleep(10 * time.Second) // The pauses are as long as they get.
		closed := time.Now()
		_ = acceptor.Close()
		<-ended
		if late := time.Since(closed); late != 0 {
			t.Errorf("the loop ended %s after the port was closed", late)
		}
	})
}
