package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

type grpcServerHandle struct {
	srv *grpc.Server
	lis net.Listener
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
	server.Sessions = sessions
	server.Groups = groups

	grpcSrv := grpc.NewServer(append(opts, streamOptions(server.Limits, security)...)...)
	workerpb.RegisterWorkerStreamServer(grpcSrv, server)
	go func() {
		if err := grpcSrv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			logger.Error("worker gRPC server stopped", "err", err)
		}
	}()
	logger.Info("worker streaming gRPC enabled", "addr", addr, "tls", security != nil)

	return &grpcServerHandle{srv: grpcSrv, lis: lis}, nil
}

func stopGRPCServer(ctx context.Context, handle *grpcServerHandle) {
	if handle == nil {
		return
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
