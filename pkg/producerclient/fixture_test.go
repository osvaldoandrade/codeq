package producerclient_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/testutil/onenode"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

const (
	token   = onenode.Token
	command = onenode.Command
)

// codeq is a server in the process of the test.
type codeq struct {
	*onenode.Server
	t *testing.T
}

func startServer(t *testing.T, change ...func(*config.Config)) *codeq {
	t.Helper()
	return &codeq{Server: onenode.New(t, change...), t: t}
}

// connection sets how a producer reaches a server.
type connection = func(s *codeq, cfg *producerclient.Config)

// transports are the ways in which creates can do that. Tasks are always read over HTTP.
var transports = map[string]connection{
	"HTTP": overHTTP,
	"stream": func(s *codeq, cfg *producerclient.Config) {
		overHTTP(s, cfg)
		cfg.Addr, cfg.DialOptions = s.Config.ProducerStreamAddr, []grpc.DialOption{s.Net.GRPC()}
	},
}

func overHTTP(s *codeq, cfg *producerclient.Config) {
	cfg.HTTPBaseURL, cfg.HTTPTransport = "http://"+s.Address, s.Net.HTTP()
}

// client returns a client with the settings, completed by those of the test server.
func (s *codeq) client(connect connection, cfg producerclient.Config) *producerclient.Client {
	s.t.Helper()
	connect(s, &cfg)
	cfg.Insecure = true
	cfg.Logger = slog.New(slog.NewTextHandler(s.t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.Token == "" && cfg.TokenSource == nil {
		cfg.Token = token
	}
	c, err := producerclient.New(cfg)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = c.Close() })
	return c
}

// produce creates a task that has to exist then.
func (s *codeq) produce(c *producerclient.Client, req producerclient.CreateRequest) string {
	s.t.Helper()
	if req.Command == "" {
		req.Command = command
	}
	id, err := c.Produce(context.Background(), req)
	if err != nil {
		s.t.Fatalf("produce %+v: %v", req, err)
	}
	return id
}

// claim gives the next task to a worker and returns its ID.
func (s *codeq) claim() string {
	s.t.Helper()
	var task domain.Task
	if status := s.Call(http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q]}`, command), &task); status != http.StatusOK {
		s.t.Fatalf("claim: %d", status)
	}
	return task.ID
}

// ends is what the worker says about a task that it has claimed.
func (s *codeq) ends(id, result string) {
	s.t.Helper()
	if status := s.Call(http.MethodPost, "/tasks/"+id+"/result", result, nil); status != http.StatusOK {
		s.t.Fatalf("the result of %s: %d", id, status)
	}
}

// waiting returns how many tasks wait to be claimed.
func (s *codeq) waiting() int {
	s.t.Helper()
	return s.waitingIn(command)
}

func (s *codeq) waitingIn(queue string) int {
	s.t.Helper()
	var stats domain.QueueStats
	if status := s.Call(http.MethodGet, "/admin/queues/"+queue, "", &stats); status != http.StatusOK {
		s.t.Fatalf("read the queue %s: %d", queue, status)
	}
	return int(stats.Ready)
}

// orders is a topic with two subscriptions: billing gets every message, and eu those of its
// region.
const orders = "orders"

func (s *codeq) makeOrders() {
	s.t.Helper()
	const policy = `{"priorityTiers":[0,3],"maxAttempts":7,"retentionSeconds":86400`
	for _, put := range [][2]string{
		{orders, policy + `}`},
		{orders + "/subscriptions/billing", policy + `}`},
		{orders + "/subscriptions/eu", policy + `,"filter":{"metadata":{"region":"eu"}}}`},
	} {
		if status := s.Call(http.MethodPut, "/admin/topics/"+put[0], put[1], nil); status != http.StatusCreated {
			s.t.Fatalf("put %s: %d", put[0], status)
		}
	}
}
