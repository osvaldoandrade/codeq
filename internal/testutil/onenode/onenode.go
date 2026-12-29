// Package onenode runs a codeQ server in the process of a test, with its HTTP API and its
// gRPC streams, and a network between it and its clients that can break.
package onenode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static" // the tokens of the server
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// Token is the one token that the server knows. It is that of a producer who may do
	// everything, and that of a worker.
	Token = "dev-token"
	// Command is what the tasks of Server.Create are for.
	Command = "GENERATE_MASTER"
)

// Server is a node without Raft. Every request and every answer of its HTTP API has to be
// as the OpenAPI document says.
type Server struct {
	Config *config.Config
	App    *server.Application
	// Address is that of the HTTP API.
	Address string
	// Net is what clients can connect through.
	Net Network

	t       *testing.T
	http    *httptest.Server
	checked *openapi.Checked
}

// New starts a server and stops it at the end of the test. The changes are made to its
// settings before that.
func New(t *testing.T, change ...func(*config.Config)) *Server {
	t.Helper()
	free, err := ports.Free(3)
	if err != nil {
		t.Fatal(err)
	}
	address := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", free[i]) }
	s := &Server{t: t, Address: address(0), Config: &config.Config{
		Timezone:                        "UTC",
		LogLevel:                        "error",
		LogFormat:                       "json",
		Env:                             "dev",
		DefaultLeaseSeconds:             60,
		RequeueInspectLimit:             50,
		LocalArtifactsDir:               t.TempDir(),
		MaxAttemptsDefault:              5,
		BackoffPolicy:                   "fixed",
		BackoffBaseSeconds:              1,
		BackoffMaxSeconds:               3,
		WebhookHmacSecret:               "secret",
		WorkerAudience:                  "codeq-worker",
		ResultWebhookMaxAttempts:        3,
		ResultWebhookBaseBackoffSeconds: 1,
		ResultWebhookMaxBackoffSeconds:  2,
		ProducerAuthProvider:            "static",
		ProducerAuthConfig:              json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:              "static",
		WorkerAuthConfig:                json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:             "pebble",
		PersistenceConfig:               json.RawMessage(fmt.Sprintf(`{"path":%q}`, t.TempDir())),
		WorkerStreamAddr:                address(1),
		ProducerStreamAddr:              address(2),
	}}
	for _, apply := range change {
		apply(s.Config)
	}
	if err := s.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Stop)
	return s
}

// Start starts a server that was stopped, at the same addresses and with its data.
func (s *Server) Start() {
	s.t.Helper()
	app, err := server.NewApplication(s.Config)
	if err != nil {
		s.t.Fatal(err)
	}
	server.SetupMappings(app)
	listener, err := net.Listen("tcp", s.Address)
	if err != nil {
		s.t.Fatal(err)
	}
	s.App, s.checked = app, openapi.Check(s.t, app.Engine)
	s.http = &httptest.Server{Listener: listener, Config: &http.Server{Handler: s.checked, ReadHeaderTimeout: time.Minute}}
	s.http.Start()
	wait.Listening(s.t, s.Config.WorkerStreamAddr)
	wait.Listening(s.t, s.Config.ProducerStreamAddr)
}

// Allow lets the requests have parameters and fields with these names, which the document
// does not mention. It holds until the server stops.
func (s *Server) Allow(names ...string) { s.checked.Allow(names...) }

// Stop ends the server and its connections.
func (s *Server) Stop() {
	s.Net.Cut() // no request holds up the end of the server
	s.http.CloseClientConnections()
	s.http.Close()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	if err := s.App.TracingShutdown(ctx); err != nil {
		s.t.Errorf("stop the server: %v", err)
	}
}

// Call sends a request to the HTTP API and reads the answer into v, which can be nil. path
// begins after /v1/codeq.
func (s *Server) Call(method, path, body string, v any) (status int) {
	s.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, "http://"+s.Address+"/v1/codeq"+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err == nil && v != nil {
		err = json.Unmarshal(answer, v)
	}
	if err != nil {
		s.t.Fatalf("%s %s: %d %s: %v", method, path, resp.StatusCode, answer, err)
	}
	return resp.StatusCode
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
	wait.Until(s.t, wait.DefaultTimeout, fmt.Sprintf("task %s to become %s", id, status), func() bool {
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
