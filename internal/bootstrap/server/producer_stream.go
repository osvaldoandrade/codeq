package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// errNoProducerValidator refuses a producer stream that could authenticate
// nobody.
var errNoProducerValidator = errors.New("producerStreamAddr set but no producer validator configured")

// startProducerStreamServer mirrors startWorkerStreamServer but for the
// producer side: the CreateTask hot path (Phase 3 of the throughput refactor) and
// the Publish events.
func startProducerStreamServer(
	cfg *config.Config,
	scheduler services.SchedulerService,
	messages producer.MessagePublisher,
	rates *ratelimit.API,
	trail producer.Trail,
	producerValidator auth.Validator,
	guide *leaders.Guide,
	node *readiness.State,
	security *tls.Config,
	groups []leadership.Group,
	logger *slog.Logger,
	opts ...grpc.ServerOption,
) (*grpcServerHandle, error) {
	addr := strings.TrimSpace(cfg.ProducerStreamAddr)
	if addr == "" {
		return nil, nil
	}
	if producerValidator == nil {
		return nil, errNoProducerValidator
	}

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("producer stream gRPC listen %s: %w", addr, err)
	}

	server := producer.New(scheduler, producerValidator, logger)
	server.Messages, server.Limits, server.RateLimits, server.Audit = messages, declaredLimits(cfg), rates, trail
	server.MaxMessageBytes = maxStreamMessageBytes(server.Limits)
	server.Groups, server.Notice, server.Leaders = groups, drain.NewNotice(), guide
	grpcSrv := grpc.NewServer(append(opts, streamOptions(server.Limits, security)...)...)
	server.Register(grpcSrv)
	checks := answerAnybody(grpcSrv, node, guide)
	go func() {
		if err := grpcSrv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			logger.Error("producer gRPC server stopped", "err", err)
		}
	}()
	logger.Info("producer streaming gRPC enabled", "addr", addr, "tls", security != nil)

	return &grpcServerHandle{srv: grpcSrv, lis: lis, notice: server.Notice, health: checks}, nil
}
