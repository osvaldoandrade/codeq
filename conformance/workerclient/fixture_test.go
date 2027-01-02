package workerclient_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/onenode"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

const token = onenode.Token

// codeq is a server.
type codeq struct {
	*onenode.Server
	t *testing.T
}

func startServer(t *testing.T, change ...func(*node.Settings)) *codeq {
	t.Helper()
	return &codeq{Server: onenode.New(t, change...), t: t}
}

// connection sets how a worker reaches a server.
type connection = func(s *codeq, cfg *workerclient.Config)

// transports are the ways in which a worker can do that.
var transports = map[string]connection{
	"HTTP": func(s *codeq, cfg *workerclient.Config) {
		cfg.HTTPBaseURL, cfg.HTTPTransport = "http://"+s.Address, s.Net.HTTP()
	},
	"stream": func(s *codeq, cfg *workerclient.Config) {
		cfg.Addr, cfg.DialOptions = s.Config.WorkerStreamAddr, []grpc.DialOption{s.Net.GRPC()}
	},
}

// worker is a client that runs.
type worker struct {
	*workerclient.Client
	cancel context.CancelFunc
	done   chan struct{}
	err    error // of Run, once done is closed

	mu      sync.Mutex
	settled map[string][]error // what OnSettled was told, by task ID
}

// work runs a worker with the settings, completed by those of the test server, until
// the test is over.
func (s *codeq) work(connect connection, cfg workerclient.Config, h workerclient.Handler) *worker {
	s.t.Helper()
	connect(s, &cfg)
	cfg.Insecure = true
	cfg.Logger = slog.New(slog.NewTextHandler(s.t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.Token == "" && cfg.TokenSource == nil {
		cfg.Token = token
	}
	if cfg.Commands == nil {
		cfg.Commands = []string{onenode.Command}
	}
	w := &worker{done: make(chan struct{}), settled: map[string][]error{}}
	cfg.OnSettled = func(t workerclient.Task, err error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.settled[t.ID] = append(w.settled[t.ID], err)
	}
	c, err := workerclient.New(cfg)
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.Client, w.cancel = c, cancel
	go func() {
		defer close(w.done)
		w.err = c.Run(ctx, h)
	}()
	s.t.Cleanup(func() {
		_ = c.Close()
		cancel()
		<-w.done
	})
	return w
}

// stop ends the context of Run and returns its error.
func (w *worker) stop() error {
	w.cancel()
	<-w.done
	return w.err
}

// settledAs returns what OnSettled was told about a task, once.
func (w *worker) settledAs(t *testing.T, id string) error {
	t.Helper()
	var told []error
	wait.Until(t, suite.Patience, "OnSettled to be called for "+id, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		told = w.settled[id]
		return len(told) > 0
	})
	if len(told) > 1 {
		t.Errorf("OnSettled was called %d times for %s: %v", len(told), id, told)
	}
	return told[0]
}
