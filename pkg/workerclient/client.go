// Package workerclient runs the tasks of a codeQ server.
//
// A Client claims tasks, hands each one to a Handler and tells the server what
// the handler returned. While a handler runs, the client keeps the lease of its
// task, so a handler may take as long as it needs.
//
//	client, err := workerclient.New(workerclient.Config{
//		HTTPBaseURL: "https://codeq.example.com",
//		Token:       token,
//		Commands:    []string{"send-email"},
//		Concurrency: 8,
//	})
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//	return client.Run(ctx, func(ctx context.Context, t workerclient.Task) workerclient.Result {
//		if err := send(ctx, t.Payload); err != nil {
//			return workerclient.NackWithBackoff(err.Error())
//		}
//		return workerclient.Completed(nil)
//	})
//
// A task is delivered at least once. When a worker dies, or loses the server for
// longer than its lease, another worker gets the task, so a handler has to bear
// that a task was begun before.
package workerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// Handler runs one task and returns what became of it. Run calls it from
// Config.Concurrency goroutines at the same time. Each of them calls it for one
// task after the other, so what a handler leaves on its goroutine is there for the
// next one: the labels of pprof.SetGoroutineLabels, a thread that it has locked and
// not unlocked, debug.SetPanicOnFault.
//
// ctx is in the trace that the task was created in. It does not end when Run is
// told to stop: a handler has Config.DrainTimeout to finish then. It ends early
// for one of three reasons, and context.Cause(ctx) says which:
//
//   - Somebody has asked to cancel the task. The cause is ErrCancelRequested. A
//     handler that stops for it returns Cancelled. One that goes on returns what
//     became of the work, and that is how the task ends.
//   - The lease is lost. The cause is ErrLeaseLost. Another worker may have the
//     task by now, and what the handler returns is dropped.
//   - Run has waited for Config.DrainTimeout. The cause is why Run stops, such as
//     that of its context. The task goes back to the queue and the delivery does
//     not count, whatever the handler returns, unless that is Completed, or
//     Cancelled for a task that somebody has asked to cancel.
//
// A handler that panics has failed: the client logs the panic with its stack, and
// the task goes back as with NackWithBackoff.
type Handler func(ctx context.Context, t Task) Result

// Config says where the server is, who the worker is and what it takes. Addr or
// HTTPBaseURL is required, and Token or TokenSource. New refuses a setting that
// would have no effect.
type Config struct {
	// Addr is the worker stream of the server (workerStreamAddr), as host:port. It
	// costs the server less than the long polls over HTTPBaseURL. Set one of the two.
	//
	// The nodes of a cluster are separated by commas. The client uses one
	// connection. It begins with any of the nodes, goes on to the next one when a
	// node does not answer, and to the leader when a node names it. In an
	// installation that spreads the leaders of its shards over the nodes on
	// purpose, each node hands out the tasks of its own shards only: run a client
	// for each node there.
	Addr string

	// HTTPBaseURL is the URL of the HTTP API, such as https://codeq.example.com, for
	// a server whose worker stream is off or cannot be reached. The client then waits
	// for tasks with long polls, one for each free handler. Several nodes are
	// separated by commas, and the client goes on to the next one when a node does not
	// answer.
	HTTPBaseURL string

	// Token goes with every request. Set either Token or TokenSource. The token of a
	// worker needs the scopes codeq:claim, codeq:heartbeat, codeq:nack and
	// codeq:result, and its eventTypes have to allow the Commands.
	Token string

	// TokenSource returns the token, for tokens that end. The client asks for one
	// before its first request, keeps it, and asks again when the server has
	// refused it. refused is that token then, and empty the first time. A source
	// that keeps its tokens must not return this one again.
	//
	// An error is an outage like any other for a worker: the client logs it and
	// asks again after a pause. It never calls TokenSource twice at the same time.
	TokenSource func(ctx context.Context, refused string) (token string, err error)

	// WorkerID is the name under which the worker holds its leases, inside the
	// tenant of its token: up to 255 printable ASCII characters. No two processes
	// may share one. Without it the client makes one of the name of the host and a
	// random part.
	WorkerID string

	// Commands are the queues the worker takes tasks from. Without any it takes
	// those that the eventTypes of its token list. "*" lists none, so a token
	// with nothing else needs Commands, and Run returns the refusal otherwise.
	Commands []string

	// Concurrency is how many handlers run at the same time. Defaults to 1.
	Concurrency int

	// BatchSize is how many tasks the client asks for at a time. They run one
	// after another in the place of one handler, so it only pays for tasks that
	// take milliseconds. Over Addr the server hears in one message what became of
	// those whose handlers return within a millisecond of each other, and stores
	// it in one go. No result waits longer than that for the next one. Defaults
	// to 1. The server refuses more than its limits.maxClaimBatch, which is 10
	// unless the operator changed it.
	BatchSize int

	// LeaseSeconds is how long the server waits for a sign of life from the
	// worker before it gives the task to another one. It does not limit how long
	// a handler takes, because the client renews the lease. 0 means the default
	// of the server.
	//
	// A node that stops waits for the handlers of a worker on its stream, for a
	// part of its shutdown.gracePeriodSeconds. It does not have to when the lease
	// is at least a minute, and half a minute longer than that setting: then the
	// worker leaves at once, and reports to the next leader.
	LeaseSeconds int

	// DrainTimeout is how long Run waits for the handlers once its context has
	// ended. Defaults to 25 seconds: Kubernetes kills a process 30 seconds after
	// it has told it to stop. A negative one gives every task back at once.
	DrainTimeout time.Duration

	// OnSettled, if set, is called once for every handler that has returned, when
	// it is known what became of its task. err is nil when the server has stored
	// what the handler returned. Otherwise it says why not: the lease was lost
	// (ErrLeaseLost), the server refused the result, the worker had to stop before
	// the handler was done, or no answer came until then. The client logs these as
	// well.
	//
	// Handlers that run at the same time have their calls at the same time. The
	// next handler begins when OnSettled has returned.
	OnSettled func(t Task, err error)

	// TracerProvider records a span around each handler, as a child of the span
	// that created the task. Defaults to otel.GetTracerProvider().
	TracerProvider trace.TracerProvider

	// TLS encrypts the connection. An empty &tls.Config{} trusts the CAs of the
	// system, and so does an https URL without it. RootCAs names the CA of the
	// server, and Certificates has the client's own certificate for a server that
	// asks for one; GetClientCertificate can return one that is renewed while the
	// client runs. TLS wins over transport credentials in DialOptions.
	TLS *tls.Config

	// Insecure says that the connection is meant to be in plaintext, as it is to
	// a server on the same machine: the token and the payloads travel readable
	// for everybody on the way. Without it New logs a warning about a connection in
	// plaintext. It excludes TLS and an https URL.
	Insecure bool

	// DialOptions are passed on to grpc.NewClient. They need Addr. When neither TLS
	// nor Insecure is set, they have to bring the transport credentials.
	DialOptions []grpc.DialOption

	// HTTPTransport carries the requests to HTTPBaseURL. Clients with the same one
	// share its connections, which helps a process with a client for each of many
	// tenants. It brings its own TLS settings, so TLS has to be empty. Close does
	// not close it.
	HTTPTransport http.RoundTripper

	// Logger defaults to slog.Default().
	Logger *slog.Logger

	// IdleBackoff has no effect.
	//
	// Deprecated: the client chooses its pauses itself. v1.0.0 removes IdleBackoff.
	IdleBackoff time.Duration
}

var (
	// ErrCancelRequested is the cause of the context of a handler when somebody
	// has asked to cancel its task. context.Cause(ctx) wraps it, with the reason
	// that was given.
	ErrCancelRequested = errors.New("workerclient: somebody has asked to cancel the task")

	// ErrLeaseLost is the cause of the context of a handler when its task is no
	// longer the worker's, because the server has not heard from the worker for as
	// long as the lease, or because the task was deleted.
	ErrLeaseLost = errors.New("workerclient: the lease of the task is lost")

	// ErrDraining was what Run returned when its node stopped.
	//
	// Deprecated: Run goes on at another node, and never returns it. v1.0.0 removes
	// ErrDraining.
	ErrDraining = errors.New("workerclient: the server hands out no more tasks on this stream")
)

// AddressError says that the address in the Config is wrong: it is none, or something else
// than codeQ answers there. New returns it for the first of the two. The second does not end
// Run, which logs it and tries again: a proxy can answer like that until its server is there.
type AddressError struct {
	// Field is the field of Config that has the address, Addr or HTTPBaseURL.
	Field string
	// Reason says what is wrong and does not name the field, for a program whose users
	// know the address by the name of a flag, for example.
	Reason string

	// err is the whole error: New finds what is wrong with the other fields too.
	err error
}

func (e *AddressError) Error() string { return e.err.Error() }

// Unwrap returns what else the error says.
func (e *AddressError) Unwrap() error { return e.err }

// exported returns err as the caller gets it, with an AddressError of this package.
func exported(err error) error {
	if err == nil {
		return nil
	}
	var wrong *remote.AddressError
	if !errors.As(err, &wrong) {
		return err
	}
	return &AddressError{Field: wrong.Field, Reason: wrong.Reason, err: err}
}

// named returns err with the name of this package before it.
func named(err error) error { return fmt.Errorf("workerclient: %w", exported(err)) }

// defaultDrainTimeout leaves 5 of the 30 seconds that Kubernetes gives a process to
// what Run does after it.
const defaultDrainTimeout = 25 * time.Second

// Client is a worker. Make one with New, and end it with Close.
type Client struct {
	cfg    Config
	remote *remote.Remote
	timing timing
	// open returns the transport for a run.
	open func(*run) transport

	// life ends with Close.
	life context.Context
	end  context.CancelCauseFunc

	mu sync.Mutex
	// running is closed when the Run that goes on has returned. It is nil without
	// one.
	running chan struct{}
}

// New checks the settings and returns a client. It does not connect: Run does.
func New(cfg Config) (*Client, error) {
	cfg.defaults()
	if err := cfg.check(); err != nil {
		return nil, err
	}
	server, err := remote.Settings{
		Addr: cfg.Addr, HTTPBaseURL: cfg.HTTPBaseURL, Token: cfg.Token, TokenSource: cfg.TokenSource,
		TLS: cfg.TLS, Insecure: cfg.Insecure, DialOptions: cfg.DialOptions, HTTPTransport: cfg.HTTPTransport, Logger: cfg.Logger,
	}.Remote()
	if err != nil {
		return nil, named(err)
	}
	c := &Client{cfg: cfg, remote: server, timing: usual}
	c.open = func(r *run) transport {
		if server.Streams != nil {
			return newOverStream(r, server, openStream)
		}
		return newOverHTTP(r, server)
	}
	c.life, c.end = context.WithCancelCause(context.Background())
	return c, nil
}

// check refuses what no server has to be asked about.
func (c *Config) check() error {
	hasAddr, hasURL := len(remote.SplitAddresses(c.Addr)) > 0, len(remote.SplitAddresses(c.HTTPBaseURL)) > 0
	switch {
	case !hasAddr && !hasURL:
		return errors.New("workerclient: Addr or HTTPBaseURL is required")
	case hasAddr && hasURL:
		return errors.New("workerclient: Addr and HTTPBaseURL exclude each other, because a worker takes its tasks from one of them")
	case !domain.ValidWorkerID(c.WorkerID):
		return fmt.Errorf("workerclient: WorkerID has to be printable ASCII of at most %d characters", domain.MaxWorkerIDLength)
	case !utf8.ValidString(strings.Join(c.Commands, "")):
		return errors.New("workerclient: Commands has a name that is not UTF-8")
	}
	return nil
}

func (c *Config) defaults() {
	c.Concurrency = max(c.Concurrency, 1)
	c.BatchSize = max(c.BatchSize, 1)
	c.LeaseSeconds = max(c.LeaseSeconds, 0)
	if c.DrainTimeout == 0 {
		c.DrainTimeout = defaultDrainTimeout
	}
	if c.WorkerID = strings.TrimSpace(c.WorkerID); c.WorkerID == "" {
		host, _ := os.Hostname() // the random part is a name too
		c.WorkerID = newName(host)
	}
}

// newName returns a name for a worker that nobody else has, which says on which host the
// worker runs.
func newName(host string) string {
	unique := uuid.NewString()[:8]
	host = strings.Map(func(r rune) rune {
		if r <= ' ' || r > '~' {
			return '-'
		}
		return r
	}, host)
	return strings.TrimPrefix(host[:min(len(host), domain.MaxWorkerIDLength-1-len(unique))]+"-"+unique, "-")
}

// Run hands tasks to h until ctx ends, and then returns nil.
//
// Nothing that passes by itself ends it: a server that does not answer, a change
// of the leader, a claim that fails. Run logs when that begins and when it is
// over, and tries again after a pause that grows up to 5 seconds. The handlers go
// on meanwhile, and what they return is delivered as soon as the server answers.
//
// Once ctx has ended, Run takes no more tasks, gives those back that no handler
// has begun, and waits for the handlers, for Config.DrainTimeout at most. Then it
// ends their contexts, gives them a second to return, gives the tasks back that are
// not done and returns. A handler that does not stop for that goes on running, and
// what it returns is dropped.
//
// Run returns an error when the server refuses for good what the client asks for,
// after it has waited for its handlers in the same way. errors.Is tells the reasons
// apart: domain.ErrUnauthorized for a token that is not valid, and for one that
// TokenSource has just returned; domain.ErrForbidden and
// domain.ErrEventTypeNotAllowed for one that does not allow the claim; and
// domain.ErrInvalidRequest for settings that are over a limit of the server.
//
// Run also returns an error, at once, when another Run of the client goes on, and
// after Close.
func (c *Client) Run(ctx context.Context, h Handler) error {
	if h == nil {
		return errors.New("workerclient: a Handler is required")
	}
	returned, err := c.begin()
	if err != nil {
		return err
	}
	defer returned()
	if err := newRun(ctx, c, h).work(); err != nil {
		return named(err)
	}
	return nil
}

// begin makes room for a Run. The caller calls returned when it is over.
func (c *Client) begin() (returned func(), err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.life.Err() != nil:
		return nil, named(remote.ErrClosed)
	case c.running != nil:
		return nil, errors.New("workerclient: the client runs already: raise Config.Concurrency for more handlers")
	}
	running := make(chan struct{})
	c.running = running
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.running = nil
		close(running)
	}, nil
}

// Close ends the client and a Run that goes on, without waiting for its handlers:
// their contexts end and their tasks go back to the queue. To let them finish, end
// the context of Run and wait until it has returned. Calling Close again does
// nothing.
func (c *Client) Close() error {
	c.end(remote.ErrClosed)
	c.mu.Lock()
	running := c.running
	c.mu.Unlock()
	if running != nil {
		<-running
	}
	c.remote.Close()
	return nil
}
