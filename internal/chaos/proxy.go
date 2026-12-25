package chaos

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Direction names one of the two byte streams of a relayed connection.
type Direction int

const (
	// Up carries what the side that dialed the proxy sends to the target.
	Up Direction = iota
	// Down carries what the target sends back.
	Down
)

const (
	proxyDialTimeout = 2 * time.Second
	proxyReadBuffer  = 16 << 10
	// proxyQueue is how many chunks one direction of one connection holds
	// while they wait out a delay or a cut; a full queue stops reading, so
	// the sender sees TCP backpressure.
	proxyQueue = 64
)

// Proxy relays TCP connections from its own loopback listener to one target
// address. The harness gives every node one Proxy per peer, so each Proxy is
// one directed link: it carries the connections one node opens to another.
//
// A direction can be blocked. Blocked bytes are held, in order, and delivered
// when the direction is unblocked: a cut never corrupts a stream, it only
// stalls it, which is what a network partition does to an open TCP
// connection. While Up is blocked the proxy does not even dial the target.
// A direction can also be delayed without lowering its throughput.
//
// The proxy opens one connection to the target for each connection it
// accepts and keeps it for as long as the accepted one lives. It never dials
// per request, so a peer that keeps its connections open costs one socket
// pair for the whole run.
type Proxy struct {
	listener net.Listener
	target   string
	// dial opens the target side of a relay.
	dial func(target string) (net.Conn, error)

	gates     [2]*gate
	delays    [2]atomic.Int64
	carried   [2]atomic.Int64
	accepted  atomic.Int64
	dialed    atomic.Int64
	exhausted atomic.Int64

	mu     sync.Mutex
	relays map[*relay]struct{}
	closed bool
	wg     sync.WaitGroup
}

// ProxyStats counts what a Proxy has carried since it started.
type ProxyStats struct {
	// Accepted is the number of connections accepted.
	Accepted int64
	// Dialed is the number of connections opened to the target.
	Dialed int64
	// PortsExhausted is the number of dials the operating system refused
	// because it had no local port left to give (EADDRNOTAVAIL). That is a
	// fault of the machine the harness runs on, not of the target.
	PortsExhausted int64
	// Up and Down are the bytes delivered in each direction.
	Up, Down int64
}

// NewProxy listens on a free loopback port and relays to target.
func NewProxy(target string) (*Proxy, error) {
	return newProxy(target, func(target string) (net.Conn, error) {
		return net.DialTimeout("tcp", target, proxyDialTimeout)
	})
}

// newProxy is NewProxy with the function that opens the target side.
func newProxy(target string, dial func(target string) (net.Conn, error)) (*Proxy, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{
		listener: l,
		target:   target,
		dial:     dial,
		gates:    [2]*gate{newGate(), newGate()},
		relays:   map[*relay]struct{}{},
	}
	p.wg.Add(1)
	go p.accept()
	return p, nil
}

// Addr is the address to dial in place of the target.
func (p *Proxy) Addr() string { return p.listener.Addr().String() }

// Target is the address the proxy relays to.
func (p *Proxy) Target() string { return p.target }

// Block stalls one direction: bytes are held until Unblock.
func (p *Proxy) Block(d Direction) { p.gates[d].block() }

// Unblock lets a blocked direction flow again, held bytes first.
func (p *Proxy) Unblock(d Direction) { p.gates[d].unblock() }

// Blocked reports whether a direction is stalled.
func (p *Proxy) Blocked(d Direction) bool { return p.gates[d].blocked() }

// SetLatency delays every byte of one direction by delay; zero removes the
// delay. Bytes already waiting keep the delay they were read with.
func (p *Proxy) SetLatency(d Direction, delay time.Duration) {
	p.delays[d].Store(int64(delay))
}

// Heal unblocks both directions and removes their delays.
func (p *Proxy) Heal() {
	for _, d := range []Direction{Up, Down} {
		p.SetLatency(d, 0)
		p.Unblock(d)
	}
}

// Stats reports what the proxy has carried so far.
func (p *Proxy) Stats() ProxyStats {
	return ProxyStats{
		Accepted: p.accepted.Load(), Dialed: p.dialed.Load(), PortsExhausted: p.exhausted.Load(),
		Up: p.carried[Up].Load(), Down: p.carried[Down].Load(),
	}
}

// Close stops listening, cuts every relayed connection and waits for the
// proxy's goroutines.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	open := make([]*relay, 0, len(p.relays))
	for r := range p.relays {
		open = append(open, r)
	}
	p.mu.Unlock()

	err := p.listener.Close()
	for _, r := range open {
		r.close()
	}
	p.wg.Wait()
	return err
}

func (p *Proxy) accept() {
	defer p.wg.Done()
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.accepted.Add(1)
		r := &relay{proxy: p, client: conn, done: make(chan struct{})}
		if !p.track(r) {
			_ = conn.Close()
			return
		}
		p.wg.Add(1)
		go r.serve()
	}
}

// connect opens the target side of one relay and counts the outcome.
func (p *Proxy) connect() (net.Conn, error) {
	conn, err := p.dial(p.target)
	if err != nil {
		if errors.Is(err, syscall.EADDRNOTAVAIL) {
			p.exhausted.Add(1)
		}
		return nil, err
	}
	p.dialed.Add(1)
	return conn, nil
}

func (p *Proxy) track(r *relay) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.relays[r] = struct{}{}
	return true
}

func (p *Proxy) forget(r *relay) {
	p.mu.Lock()
	delete(p.relays, r)
	p.mu.Unlock()
}

// relay is one connection through the proxy: the accepted client side and,
// once dialed, the target side.
type relay struct {
	proxy  *Proxy
	client net.Conn
	done   chan struct{}

	mu     sync.Mutex
	target net.Conn
	closed bool
}

// chunk is a run of bytes read from one side and the time it may be written
// to the other.
type chunk struct {
	due  time.Time
	data []byte
}

func (r *relay) serve() {
	defer r.proxy.wg.Done()
	defer r.close()
	// A link cut towards the target lets nothing through, not even the
	// connection attempt.
	if !r.proxy.gates[Up].wait(r.done) {
		return
	}
	target, err := r.proxy.connect()
	if err != nil || !r.attach(target) {
		return
	}
	var pipes sync.WaitGroup
	pipes.Add(2)
	go func() { defer pipes.Done(); r.pipe(Up, r.client, target) }()
	go func() { defer pipes.Done(); r.pipe(Down, target, r.client) }()
	pipes.Wait()
}

// attach records the target side, unless the relay closed while dialing.
func (r *relay) attach(target net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		_ = target.Close()
		return false
	}
	r.target = target
	return true
}

// close cuts both sides. It is safe to call more than once.
func (r *relay) close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	target := r.target
	r.mu.Unlock()

	close(r.done)
	_ = r.client.Close()
	if target != nil {
		_ = target.Close()
	}
	r.proxy.forget(r)
}

// pipe moves one direction: a reader queues what it reads with the time it
// is due, and the writer delivers each chunk once it is due and the
// direction is not blocked. When either side ends, the whole relay ends.
func (r *relay) pipe(d Direction, src, dst net.Conn) {
	queue := make(chan chunk, proxyQueue)
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		r.read(d, src, queue)
	}()
	r.write(d, dst, queue)
	r.close()
	<-reading
}

func (r *relay) write(d Direction, dst net.Conn, queue <-chan chunk) {
	for c := range queue {
		if !waitUntil(c.due, r.done) || !r.proxy.gates[d].wait(r.done) {
			return
		}
		if _, err := dst.Write(c.data); err != nil {
			return
		}
		r.proxy.carried[d].Add(int64(len(c.data)))
	}
}

func (r *relay) read(d Direction, src net.Conn, queue chan<- chunk) {
	defer close(queue)
	buf := make([]byte, proxyReadBuffer)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			c := chunk{due: time.Now().Add(time.Duration(r.proxy.delays[d].Load())), data: append([]byte(nil), buf[:n]...)}
			select {
			case queue <- c:
			case <-r.done:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// waitUntil sleeps until due and reports false if done closed first.
func waitUntil(due time.Time, done <-chan struct{}) bool {
	wait := time.Until(due)
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-done:
		return false
	}
}

// gate holds back one direction of a link while it is cut.
type gate struct {
	mu sync.Mutex
	// open is closed while traffic may pass and replaced by a fresh
	// channel when the direction is blocked.
	open chan struct{}
}

func newGate() *gate {
	g := &gate{open: make(chan struct{})}
	close(g.open)
	return g
}

func (g *gate) blocked() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
		return false
	default:
		return true
	}
}

func (g *gate) block() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
		g.open = make(chan struct{})
	default:
	}
}

func (g *gate) unblock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
	default:
		close(g.open)
	}
}

// wait returns true once the gate is open and false if done closes first.
func (g *gate) wait(done <-chan struct{}) bool {
	g.mu.Lock()
	open := g.open
	g.mu.Unlock()
	select {
	case <-open:
		return true
	case <-done:
		return false
	}
}
