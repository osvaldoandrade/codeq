package suite

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	reflectiongrpc "google.golang.org/grpc/reflection/grpc_reflection_v1"
)

const (
	Serving    = healthgrpc.HealthCheckResponse_SERVING
	NotServing = healthgrpc.HealthCheckResponse_NOT_SERVING
)

// StreamPort is one of the two ports, as a client that has no token reaches it.
type StreamPort struct {
	T    *testing.T
	Ctx  context.Context
	Conn *grpc.ClientConn
	// service is the name of its stream.
	Service string
}

func DialPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials, stream grpc.ServiceDesc) StreamPort {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return StreamPort{t, ctx, conn, stream.ServiceName}
}

func WorkerPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials) StreamPort {
	t.Helper()
	return DialPort(ctx, t, addr, creds, workerv1.WorkerStream_ServiceDesc)
}

func ProducerPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials) StreamPort {
	t.Helper()
	return DialPort(ctx, t, addr, creds, producerv1.ProducerStream_ServiceDesc)
}

func (p StreamPort) Health(service string) (healthgrpc.HealthCheckResponse_ServingStatus, error) {
	answer, err := healthgrpc.NewHealthClient(p.Conn).Check(p.Ctx, &healthgrpc.HealthCheckRequest{Service: service})
	return answer.GetStatus(), err
}

// Becomes waits until the health of a service is want. A node on a busy machine is not
// ready for a moment when a check of it takes too long.
func (p StreamPort) Becomes(service string, want healthgrpc.HealthCheckResponse_ServingStatus) {
	p.T.Helper()
	wait.Until(p.T, 20*time.Second, fmt.Sprintf("the health of %q at %s to be %v", service, p.Conn.Target(), want), func() bool {
		got, err := p.Health(service)
		return err == nil && got == want
	})
}

func (p StreamPort) Watch(service string) healthgrpc.Health_WatchClient {
	p.T.Helper()
	stream, err := healthgrpc.NewHealthClient(p.Conn).Watch(p.Ctx, &healthgrpc.HealthCheckRequest{Service: service})
	if err != nil {
		p.T.Fatal(err)
	}
	return stream
}

// Told reads a Watch until it says want.
func (p StreamPort) Told(stream healthgrpc.Health_WatchClient, want healthgrpc.HealthCheckResponse_ServingStatus) {
	p.T.Helper()
	for {
		got, err := stream.Recv()
		if err != nil {
			p.T.Fatalf("the Watch at %s ended with %v before it said %v", p.Conn.Target(), err, want)
		}
		if got.GetStatus() == want {
			return
		}
	}
}

// Reflection opens a stream on which the port answers questions about itself.
func (p StreamPort) Reflection() reflectiongrpc.ServerReflection_ServerReflectionInfoClient {
	p.T.Helper()
	stream, err := reflectiongrpc.NewServerReflectionClient(p.Conn).ServerReflectionInfo(p.Ctx)
	if err != nil {
		p.T.Fatal(err)
	}
	return stream
}

// Reflect asks the port about itself.
func (p StreamPort) Reflect(req *reflectiongrpc.ServerReflectionRequest) *reflectiongrpc.ServerReflectionResponse {
	p.T.Helper()
	stream := p.Reflection()
	answer := AnswerTo(p.T, stream, req)
	if err := stream.CloseSend(); err != nil {
		p.T.Error(err)
	}
	return answer
}

// ListServices asks for the names of the services on a port.
func ListServices() *reflectiongrpc.ServerReflectionRequest {
	return &reflectiongrpc.ServerReflectionRequest{MessageRequest: &reflectiongrpc.ServerReflectionRequest_ListServices{}}
}

// Services returns the names of the services on the port.
func (p StreamPort) Services() []string {
	p.T.Helper()
	var names []string
	for _, service := range p.Reflect(ListServices()).GetListServicesResponse().GetService() {
		names = append(names, service.GetName())
	}
	slices.Sort(names)
	return names
}
