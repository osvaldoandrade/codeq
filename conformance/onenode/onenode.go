// Package onenode runs a codeQ server as a process, with its HTTP API and its gRPC streams, and
// a network between it and its clients that can break. It is for the tests of the clients in Go.
package onenode

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// Token is the one token that the server knows. It is that of a producer who may do
	// everything, and that of a worker.
	Token = node.Token
	// Command is what the tasks of Server.Create are for.
	Command = "GENERATE_MASTER"
)

// Server is a node without Raft. Every request and every answer of its HTTP API has to be
// as the OpenAPI document says.
type Server struct {
	// Node is the process, and Config its settings.
	Node   *node.Node
	Config *node.Settings
	// Address is that of the HTTP API.
	Address string
	// Net is what clients can connect through.
	Net Network

	t *testing.T
}

// New starts a server and stops it at the end of the test. The changes are made to its
// settings before that.
func New(t *testing.T, change ...func(*node.Settings)) *Server {
	t.Helper()
	s := Prepare(t, change...)
	s.Node.Start()
	return s
}

// Prepare is New for a server that the test starts.
func Prepare(t *testing.T, change ...func(*node.Settings)) *Server {
	t.Helper()
	settings, streams := node.Basic(t.TempDir()), node.Addresses(t, 2)
	settings.WorkerAuthConfig = []byte(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`)
	settings.WorkerStreamAddr, settings.ProducerStreamAddr = streams[0], streams[1]
	for _, apply := range change {
		apply(settings)
	}
	n := node.Configured(t, settings)
	return &Server{Node: n, Config: settings, Address: strings.TrimPrefix(n.URL(), "http://"), t: t}
}

// Start starts a server that was stopped, at the same addresses and with its data.
func (s *Server) Start() {
	s.t.Helper()
	s.Node.Start()
}

// Allow lets the requests have parameters and fields with these names, which the document
// does not mention.
func (s *Server) Allow(names ...string) { s.Node.Allow(names...) }

// Stop ends the server and its connections.
func (s *Server) Stop() {
	s.t.Helper()
	s.Net.Cut() // no request holds up the end of the server
	s.Node.Stop()
}

// Call sends a request to the HTTP API and reads the answer into v, which can be nil. path
// begins after /v1/codeq.
func (s *Server) Call(method, path, body string, v any) (status int) {
	s.t.Helper()
	return s.Node.Call(method, path, body, v)
}

// Create makes a task with an ID and more fields, which begin with a comma.
func (s *Server) Create(id, more string) {
	s.t.Helper()
	body := fmt.Sprintf(`{"command":%q,"taskId":%q,"payload":{"id":%q}%s}`, Command, id, id, more)
	if status := s.Call(http.MethodPost, "/tasks", body, nil); status != http.StatusAccepted {
		s.t.Fatalf("create %s: %d", id, status)
	}
}

// Task returns a task that exists.
func (s *Server) Task(id string) domain.Task {
	s.t.Helper()
	var task domain.Task
	if status := s.Call(http.MethodGet, "/tasks/"+id, "", &task); status != http.StatusOK {
		s.t.Fatalf("read %s: %d", id, status)
	}
	return task
}

// Becomes waits until a task has a status, and returns it.
func (s *Server) Becomes(id string, status domain.TaskStatus) domain.Task {
	s.t.Helper()
	var task domain.Task
	wait.Until(s.t, suite.Patience, fmt.Sprintf("task %s to become %s", id, status), func() bool {
		task = s.Task(id)
		return task.Status == status
	})
	return task
}

// Network is what the clients of a server connect through. It can break.
type Network struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
	down  bool
}

// HTTP returns a transport that goes through the network.
func (n *Network) HTTP() *http.Transport {
	return &http.Transport{
		MaxIdleConnsPerHost: 100,
		DialContext:         func(ctx context.Context, _, address string) (net.Conn, error) { return n.dial(ctx, address) },
	}
}

// GRPC lets a gRPC client go through the network.
func (n *Network) GRPC() grpc.DialOption { return grpc.WithContextDialer(n.dial) }

func (n *Network) dial(ctx context.Context, address string) (net.Conn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		return nil, errors.New("the network is down")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	if n.conns == nil {
		n.conns = map[net.Conn]struct{}{}
	}
	n.conns[conn] = struct{}{}
	return conn, nil
}

// Cut closes every connection. New ones can be made.
func (n *Network) Cut() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for conn := range n.conns {
		_ = conn.Close()
	}
	clear(n.conns)
}

// Interrupt cuts the connections and lets nobody connect for the time d.
func (n *Network) Interrupt(d time.Duration) {
	n.Down(true)
	n.Cut()
	time.Sleep(d)
	n.Down(false)
}

// Down lets nobody connect, or everybody again.
func (n *Network) Down(down bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down = down
}
