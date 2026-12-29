// Package health answers the health checks of gRPC, grpc.health.v1, for the probes and
// the load balancers that ask a server in this way.
//
// The server as a whole, whose name is empty, is serving while its node is ready on GET
// /readyz. A service of streams is serving while a stream can work on the node, which has
// to lead a shard for that. A follower of a Raft cluster is ready and leads none: a load
// balancer that asks for the service finds the leader, and a probe that decides about the
// node has to ask for the server.
package health

import (
	"context"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// maxAge is how old the readiness in an answer may be, and how often a Watch looks for a
// new one. No token is needed to ask, so the checks of the node run once in this time,
// however many ask.
const maxAge = time.Second

var (
	errUnknownService = status.Error(codes.NotFound, "unknown service")
	errStopping       = status.Error(codes.Unavailable, "the server is stopping")
)

// Server is the health of the services on one listener.
type Server struct {
	healthgrpc.UnimplementedHealthServer

	ready    func(ctx context.Context) bool
	leads    func() bool
	services []string // "" is the server as a whole

	// leaving is done when nothing is serving any more, and stopping when every Watch
	// has to end.
	leaving, stopping context.Context
	leave, stop       context.CancelFunc

	mu    sync.Mutex
	last  bool
	asked time.Time // when ready gave last
}

// Register adds the health service to srv. It knows the services that srv has by then.
// ready says whether the node can serve its role, and leads whether it leads a shard. A
// Watch asks leads every second, so it has to be cheap.
func Register(srv *grpc.Server, ready func(ctx context.Context) bool, leads func() bool) *Server {
	s := &Server{ready: ready, leads: leads, services: []string{""}}
	s.leaving, s.leave = context.WithCancel(context.Background())
	s.stopping, s.stop = context.WithCancel(context.Background())
	for name := range srv.GetServiceInfo() {
		s.services = append(s.services, name)
	}
	healthgrpc.RegisterHealthServer(srv, s)
	return s
}

// Leave says that nothing is serving any more, whatever ready says. Whoever watches
// hears it at once. A nil Server has nothing to say.
func (s *Server) Leave() {
	if s != nil {
		s.leave()
	}
}

// Stop ends every Watch, after it has said that nothing is serving any more. A Watch has
// no end of its own, and a server that stops gracefully waits for all its streams.
func (s *Server) Stop() {
	if s != nil {
		s.leave()
		s.stop()
	}
}

// Check returns the health of a service now.
func (s *Server) Check(ctx context.Context, req *healthgrpc.HealthCheckRequest) (*healthgrpc.HealthCheckResponse, error) {
	if !slices.Contains(s.services, req.GetService()) {
		return nil, errUnknownService
	}
	return &healthgrpc.HealthCheckResponse{Status: s.health(ctx, req.GetService())}, nil
}

// Watch returns the health of a service now and again whenever it changes. It says of a
// service that the server does not have that it is unknown, and stays open, as the
// protocol wants it.
func (s *Server) Watch(req *healthgrpc.HealthCheckRequest, stream healthgrpc.Health_WatchServer) error {
	ctx := stream.Context()
	known := slices.Contains(s.services, req.GetService())
	ticker := time.NewTicker(maxAge)
	defer ticker.Stop()
	told := healthgrpc.HealthCheckResponse_UNKNOWN
	leaving := s.leaving.Done()
	for {
		last := s.stopping.Err() != nil
		now := healthgrpc.HealthCheckResponse_SERVICE_UNKNOWN
		if known {
			now = s.health(ctx, req.GetService())
		}
		if now != told {
			if err := stream.Send(&healthgrpc.HealthCheckResponse{Status: now}); err != nil {
				return err
			}
			told = now
		}
		if last {
			return errStopping
		}
		select {
		case <-ticker.C:
		case <-leaving:
			leaving = nil // it is said once
		case <-s.stopping.Done():
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
	}
}

// health returns the health of a service, or of the server as a whole.
func (s *Server) health(ctx context.Context, service string) healthgrpc.HealthCheckResponse_ServingStatus {
	if s.leaving.Err() == nil && s.nodeReady(ctx) && (service == "" || s.leads()) {
		return healthgrpc.HealthCheckResponse_SERVING
	}
	return healthgrpc.HealthCheckResponse_NOT_SERVING
}

// nodeReady returns an answer of ready that is not older than maxAge.
func (s *Server) nodeReady(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.asked) >= maxAge {
		// The answer is for the others too, so it does not end with the call that asks.
		s.last = s.ready(context.WithoutCancel(ctx))
		s.asked = time.Now()
	}
	return s.last
}
