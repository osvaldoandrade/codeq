// Package server runs a codeQ server.
//
// It is the one public entry point that composes the server. cmd/server is a
// call to Main, and a program that needs something compiled in, most often an
// authentication provider, is its own main that calls Main too:
//
//	func main() {
//		auth.RegisterProvider("apikey", newAPIKeyValidator)
//		server.Main()
//	}
//
// Main reads the command line. The flag --validate checks the configuration
// instead of serving it, and the command restore writes a data directory from a
// backup. Run and Validate do the first two for a program that has a command
// line or a context of its own.
//
// A provider registered with auth.RegisterProvider is selected by the
// configuration (producerAuthProvider, workerAuthProvider) like the built-in
// ones: jwks, multi and static are registered by importing this package.
// WithProducerValidator and WithWorkerValidator install a validator that is
// already built instead. examples/custom-auth is a complete program.
//
// Importing the package also registers the net/http/pprof handlers on
// http.DefaultServeMux, as cmd/server always did. Run serves that mux only on
// the separate listener that CODEQ_PPROF=1 opens, never on the API port.
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof" // #nosec G108 -- opt-in pprof uses a separate loopback listener by default.
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
	_ "time/tzdata" // The time zones the server knows do not depend on the machine: an unknown one stops the start.

	bootstrap "github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/memlimit"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/jwks"   // Register default JWKS auth provider
	_ "github.com/osvaldoandrade/codeq/pkg/auth/multi"  // Register bounded multi-provider auth
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static" // Register static token auth provider (dev/local)
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	// httpShutdownTimeout bounds the wait for requests in flight when the
	// server stops.
	httpShutdownTimeout = 10 * time.Second
	// closeTimeout bounds the flush of buffered spans and the stop of the
	// gRPC streams before the stores close.
	closeTimeout = 5 * time.Second
	// readHeaderTimeout bounds how long a client may take to send its
	// request headers.
	readHeaderTimeout = 5 * time.Second
	// defaultPprofAddr keeps the profiling listener on the loopback
	// interface unless the operator chooses otherwise.
	defaultPprofAddr = "127.0.0.1:6060"
)

// Option configures Run.
type Option func(*options)

type options struct {
	cfg      *config.Config
	producer auth.Validator
	worker   auth.Validator
	// drain is how long the requests in flight get to finish when the
	// server stops. Tests shorten it.
	drain time.Duration
	// listening, when set, receives the listener of the HTTP API before
	// it serves. Tests use it to serve on port 0.
	listening func(net.Listener)
}

func newOptions(opts []Option) *options {
	o := &options{drain: httpShutdownTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	return o
}

// WithConfig makes Run serve cfg instead of loading the configuration from
// CODEQ_CONFIG_PATH and the environment. Run validates cfg and overlays
// nothing on it: no configuration variable of the environment and no
// default. What Run reads apart from the configuration (CODEQ_PPROF,
// CODEQ_PPROF_ADDR, GOMEMLIMIT) is still read. A nil cfg is ignored.
func WithConfig(cfg *config.Config) Option {
	return func(o *options) {
		if cfg != nil {
			o.cfg = cfg
		}
	}
}

// WithProducerValidator makes the server authenticate producers with v
// instead of the provider that producerAuthProvider names. A nil v is
// ignored.
func WithProducerValidator(v auth.Validator) Option {
	return func(o *options) {
		if v != nil {
			o.producer = v
		}
	}
}

// WithWorkerValidator makes the server authenticate workers with v instead
// of the provider that workerAuthProvider names. A nil v is ignored.
func WithWorkerValidator(v auth.Validator) Option {
	return func(o *options) {
		if v != nil {
			o.worker = v
		}
	}
}

// Run starts a codeQ server and serves until ctx is canceled or the process
// receives SIGINT or SIGTERM. It then stops accepting requests, ends a backup
// that is being sent, waits up to ten seconds for the other requests in flight
// and closes the connections of those that are still not done, flushes buffered
// trace spans, closes the stores and returns nil. When ctx is already done, Run
// returns nil without starting anything.
//
// Unless WithConfig is given, the configuration is the file named by
// CODEQ_CONFIG_PATH, if any, overlaid by the environment and the defaults
// (config.Check). Run treats the process as its own: it logs to the standard
// output at the configured logLevel and in the configured logFormat, makes
// that logger the default of log/slog, sets the Go soft memory limit from the
// container limit, listens on the configured port and, when CODEQ_PPROF=1,
// serves net/http/pprof on CODEQ_PPROF_ADDR (127.0.0.1:6060 by default) with
// mutex and block profiling on.
//
// A listener that the configuration has a certificate for speaks TLS, and Run
// reads its files again when they change (docs/security/transport.md).
//
// Run returns an error when the configuration cannot be loaded or is invalid
// (it joins everything that is wrong with it, a config.RemovedKeyError for a
// setting that no longer exists included), when the server cannot be built,
// which includes a certificate that cannot be read, and when the HTTP listener
// cannot be opened or fails. It also stops, in the same way, and returns the
// reason when the node cannot stay in its Raft cluster: its data belongs to
// another cluster, or the cluster has been upgraded past what this build
// supports. Everything Run opened is closed before it returns.
func Run(ctx context.Context, opts ...Option) error {
	if ctx.Err() != nil {
		return nil
	}
	o := newOptions(opts)
	cfg, err := o.config()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	logger := cfg.Logger(os.Stdout)
	setDefaultLogger(logger)
	if o.cfg == nil {
		logConfiguration(logger, cfg)
	}
	setMemoryLimit(cfg)

	app, err := bootstrap.NewApplication(cfg, o.applicationOptions()...)
	if err != nil {
		return fmt.Errorf("init app: %w", err)
	}
	bootstrap.SetupMappings(app)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           app.Engine,
		ReadHeaderTimeout: readHeaderTimeout,
		TLSConfig:         app.HTTPTLS,
	}
	// A backup takes as long as its client reads, so the wait for the requests in
	// flight begins with the end of it.
	srv.RegisterOnShutdown(app.EndDownloads)
	lis, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		closeApplication(ctx, app)
		return fmt.Errorf("http server: %w", err)
	}
	// The deferred calls run in reverse: the profiling listener closes, the
	// application closes, and only then are the signals released, so a
	// second signal during the shutdown does not kill the process halfway
	// through it.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer closeApplication(ctx, app)
	defer startPprof()()
	if o.listening != nil {
		o.listening(lis)
	}
	ctx, fatal := untilFatal(ctx, app.Fatal)
	if err := serve(ctx, srv, lis, o.drain); err != nil {
		return err
	}
	return fatal()
}

// untilFatal returns a context that also ends when reason delivers an error,
// and a function that returns that error once the context has ended, or nil
// when it ended for another reason.
func untilFatal(ctx context.Context, reason <-chan error) (context.Context, func() error) {
	ctx, cancel := context.WithCancel(ctx)
	received := make(chan error, 1)
	go func() {
		defer cancel()
		select {
		case err := <-reason:
			received <- fmt.Errorf("server stopped: %w", err)
		case <-ctx.Done():
			received <- nil
		}
	}()
	return ctx, func() error {
		cancel()
		return <-received
	}
}

// serve answers requests on lis, with TLS when srv has a certificate, until
// ctx ends, then stops accepting and gives the requests in flight up to drain
// to finish. It returns once srv has stopped serving, so the listener is
// closed by then.
func serve(ctx context.Context, srv *http.Server, lis net.Listener, drain time.Duration) error {
	accept := srv.Serve
	if srv.TLSConfig != nil {
		accept = func(lis net.Listener) error { return srv.ServeTLS(lis, "", "") }
	}
	served := make(chan error, 1)
	go func() { served <- accept(lis) }()
	var err error
	returned := false
	select {
	case err = <-served:
		// It returns before Shutdown only when the listener failed.
		returned = true
	case <-ctx.Done():
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer cancel()
	if srv.Shutdown(drainCtx) != nil {
		// The wait is over. Closing the connections that are still open
		// cancels their requests, so no handler goes on using the stores
		// that close next.
		_ = srv.Close()
	}
	if !returned {
		err = <-served
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	return nil
}

// config returns the configuration to serve. Like config.Check, it returns
// what it could read together with the error that says what is wrong with it.
func (o *options) config() (*config.Config, error) {
	if o.cfg != nil {
		return o.cfg, o.cfg.Validate()
	}
	return config.Check(os.Getenv("CODEQ_CONFIG_PATH"))
}

// setDefaultLogger makes logger the default of log/slog, where the middleware,
// the stores and the JWKS validator log.
//
// The log package keeps the output it has. slog.SetDefault would pass its
// lines on to logger as information, and libraries write there what went
// wrong: Pebble reports a fatal error that way and ends the process, which at
// logLevel: warn would then end without a word.
func setDefaultLogger(logger *slog.Logger) {
	out, flags := log.Writer(), log.Flags()
	slog.SetDefault(logger)
	log.SetOutput(out)
	log.SetFlags(flags)
}

// logConfiguration logs what was loaded: the settings that decide how the
// server behaves and the ones it runs without.
func logConfiguration(logger *slog.Logger, cfg *config.Config) {
	if cfg.IdentityServiceURL == config.DefaultIdentityServiceURL {
		logger.Warn("identityServiceUrl is the built-in default", "identityServiceUrl", cfg.IdentityServiceURL)
	}
	if cfg.IdentityServiceApiKey == "" {
		logger.Warn("identityServiceApiKey is not set; acceptable in dev only")
	}
	logger.Info("configuration loaded",
		"env", cfg.Env, "port", cfg.Port, "persistence", cfg.PersistenceProvider, "identity", cfg.IdentityServiceURL,
		"timezone", cfg.Timezone, "leaseSeconds", cfg.DefaultLeaseSeconds, "inspectLimit", cfg.RequeueInspectLimit)
}

func (o *options) applicationOptions() []bootstrap.ApplicationOption {
	var opts []bootstrap.ApplicationOption
	if o.producer != nil {
		opts = append(opts, bootstrap.WithProducerValidator(o.producer))
	}
	if o.worker != nil {
		opts = append(opts, bootstrap.WithWorkerValidator(o.worker))
	}
	return opts
}

// setMemoryLimit keeps the Go heap (which, with CGO disabled, also holds
// Pebble's cache and memtables) below the container limit; an explicit
// GOMEMLIMIT wins.
func setMemoryLimit(cfg *config.Config) {
	mem, err := memlimit.ConfigureProcess(cfg.Memory.LimitBytes, cfg.Memory.GoMemoryLimitFraction, memlimit.Source{}, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[WARN] memory limit detection:", err)
	}
	fmt.Fprintf(os.Stderr, "[INFO] memory: container limit=%d (%s), go soft limit=%d (%s)\n",
		mem.LimitBytes, mem.LimitSource, mem.GoLimitBytes, mem.GoLimitSource)
}

// closeApplication flushes the trace exporter and closes the gRPC streams,
// Raft and the stores. It runs once the HTTP server has stopped, so the
// spans of the last requests are included.
func closeApplication(ctx context.Context, app *bootstrap.Application) {
	if app.TracingShutdown == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	_ = app.TracingShutdown(ctx)
}

// startPprof serves net/http/pprof when CODEQ_PPROF=1, on a listener of its
// own so profiling never competes with the API server's request handlers.
// Mutex and block profiling are switched on too, so contention shows up in
// the samples. It returns the function that closes the listener and waits
// for it to be closed.
func startPprof() (stop func()) {
	if os.Getenv("CODEQ_PPROF") != "1" {
		return func() {}
	}
	runtime.SetMutexProfileFraction(1)
	runtime.SetBlockProfileRate(1)
	addr := os.Getenv("CODEQ_PPROF_ADDR")
	if addr == "" {
		addr = defaultPprofAddr
	}
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: readHeaderTimeout}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "[WARN] pprof server:", err)
		}
	}()
	return func() {
		_ = srv.Close()
		<-done
	}
}
