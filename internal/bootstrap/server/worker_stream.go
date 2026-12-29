package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/health"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

type grpcServerHandle struct {
	srv *grpc.Server
	lis net.Listener
	// notice tells the streams of the server to end.
	notice *drain.Notice
	// health has to stop before srv, which waits for whoever watches it.
	health *health.Server
}

// answerAnybody adds to a listener what it answers without a token: whether its services
// are serving, for probes and load balancers, and which methods and messages they have.
// It is called when the services are there. Neither answer has data of a tenant.
func answerAnybody(srv *grpc.Server, node *readiness.State, guide *leaders.Guide) *health.Server {
	checks := health.Register(srv, func(ctx context.Context) bool { return node.Probe(ctx).Ready() }, guide.Leads)
	reflection.Register(srv)
	return checks
}

// leave tells whoever asks for the health of the server that it serves no longer.
func (h *grpcServerHandle) leave() {
	if h != nil {
		h.health.Leave()
	}
}

// streams returns how many streams the server has, and how many have ended because their
// time was over. A server that was not started has none.
func (h *grpcServerHandle) streams() (open, unfinished int64) {
	if h == nil {
		return 0, 0
	}
	return h.notice.Streams()
}

// announced returns where the node says that it takes the streams of h, on GET
// /version: at the address that its settings give the clients or, without one, at the
// port of the listener.
func (h *grpcServerHandle) announced(advertised string) string {
	if h == nil {
		return ""
	}
	if addr := strings.TrimSpace(advertised); addr != "" {
		return addr
	}
	_, port, err := net.SplitHostPort(h.lis.Addr().String())
	if err != nil {
		return ""
	}
	return ":" + port
}

// errNoWorkerValidator refuses a worker stream that could authenticate nobody.
var errNoWorkerValidator = errors.New("workerStreamAddr set but no worker validator configured")

func startWorkerStreamServer(
	cfg *config.Config,
	scheduler services.SchedulerService,
	results services.ResultsService,
	rates *ratelimit.API,
	workerValidator auth.Validator,
	producerValidator auth.Validator,
	sessions *worker.Sessions,
	guide *leaders.Guide,
	node *readiness.State,
	security *tls.Config,
	groups []leadership.Group,
	logger *slog.Logger,
	opts ...grpc.ServerOption,
) (*grpcServerHandle, error) {
	addr := strings.TrimSpace(cfg.WorkerStreamAddr)
	if addr == "" {
		return nil, nil
	}
	if workerValidator == nil {
		return nil, errNoWorkerValidator
	}

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("worker stream gRPC listen %s: %w", addr, err)
	}

	server := worker.New(
		scheduler,
		results,
		workerValidator,
		logger,
		cfg.DefaultLeaseSeconds,
	)
	server.ProducerValidator = producerValidator
	server.Limits, server.RateLimits = declaredLimits(cfg), rates
	server.MaxMessageBytes = maxStreamMessageBytes(server.Limits)
	server.Groups, server.Sessions, server.Notice, server.Leaders = groups, sessions, drain.NewNotice(), guide

	grpcSrv := grpc.NewServer(append(opts, streamOptions(server.Limits, security)...)...)
	server.Register(grpcSrv)
	checks := answerAnybody(grpcSrv, node, guide)
	go func() {
		if err := grpcSrv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			logger.Error("worker gRPC server stopped", "err", err)
		}
	}()
	logger.Info("worker streaming gRPC enabled", "addr", addr, "tls", security != nil)

	return &grpcServerHandle{srv: grpcSrv, lis: lis, notice: server.Notice, health: checks}, nil
}

// cutTime is how much earlier the streams end by themselves than they are cut. They have
// the time to say so then.
const cutTime = 250 * time.Millisecond

// stopGRPCServers ends the streams of all servers at the same time.
func stopGRPCServers(ctx context.Context, handles ...*grpcServerHandle) {
	var stopping sync.WaitGroup
	for _, handle := range handles {
		stopping.Go(func() { stopGRPCServer(ctx, handle) })
	}
	stopping.Wait()
}

// stopGRPCServer refuses new streams and has the clients of the open ones finish. It cuts
// what is left when ctx ends.
func stopGRPCServer(ctx context.Context, handle *grpcServerHandle) {
	if handle == nil {
		return
	}
	handle.health.Stop()
	if by, bounded := ctx.Deadline(); bounded {
		handle.notice.Give(by.Add(-cutTime))
	}
	if handle.srv != nil {
		done := make(chan struct{})
		go func() {
			handle.srv.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			// Stop cuts the streams and does not wait for the work they have in
			// progress, which uses the stores. GracefulStop does, and ends now.
			handle.srv.Stop()
			<-done
		}
	}
	if handle.lis != nil {
		_ = handle.lis.Close()
	}
}
