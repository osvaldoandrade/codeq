package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	reflectiongrpc "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// What the ports of the streams answer without a token: the health of their services,
// and what these look like.

const (
	serving    = healthgrpc.HealthCheckResponse_SERVING
	notServing = healthgrpc.HealthCheckResponse_NOT_SERVING
)

// streamPort is one of the two ports, as a client that has no token reaches it.
type streamPort struct {
	t    *testing.T
	ctx  context.Context
	conn *grpc.ClientConn
	// v1 and old are the names of its service.
	v1, old string
}

func dialPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials, v1, old grpc.ServiceDesc) streamPort {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return streamPort{t, ctx, conn, v1.ServiceName, old.ServiceName}
}

func workerPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials) streamPort {
	t.Helper()
	return dialPort(ctx, t, addr, creds, workerv1.WorkerStream_ServiceDesc, workerpb.WorkerStream_ServiceDesc)
}

func producerPort(ctx context.Context, t *testing.T, addr string, creds credentials.TransportCredentials) streamPort {
	t.Helper()
	return dialPort(ctx, t, addr, creds, producerv1.ProducerStream_ServiceDesc, producerpb.ProducerStream_ServiceDesc)
}

func (p streamPort) health(service string) (healthgrpc.HealthCheckResponse_ServingStatus, error) {
	answer, err := healthgrpc.NewHealthClient(p.conn).Check(p.ctx, &healthgrpc.HealthCheckRequest{Service: service})
	return answer.GetStatus(), err
}

// becomes waits until the health of a service is want. A node on a busy machine is not
// ready for a moment when a check of it takes too long.
func (p streamPort) becomes(service string, want healthgrpc.HealthCheckResponse_ServingStatus) {
	p.t.Helper()
	wait.Until(p.t, 20*time.Second, fmt.Sprintf("the health of %q at %s to be %v", service, p.conn.Target(), want), func() bool {
		got, err := p.health(service)
		return err == nil && got == want
	})
}

func (p streamPort) watch(service string) healthgrpc.Health_WatchClient {
	p.t.Helper()
	stream, err := healthgrpc.NewHealthClient(p.conn).Watch(p.ctx, &healthgrpc.HealthCheckRequest{Service: service})
	if err != nil {
		p.t.Fatal(err)
	}
	return stream
}

// told reads a Watch until it says want.
func (p streamPort) told(stream healthgrpc.Health_WatchClient, want healthgrpc.HealthCheckResponse_ServingStatus) {
	p.t.Helper()
	for {
		got, err := stream.Recv()
		if err != nil {
			p.t.Fatalf("the Watch at %s ended with %v before it said %v", p.conn.Target(), err, want)
		}
		if got.GetStatus() == want {
			return
		}
	}
}

// reflect asks the port about itself.
func (p streamPort) reflect(req *reflectiongrpc.ServerReflectionRequest) *reflectiongrpc.ServerReflectionResponse {
	p.t.Helper()
	stream, err := reflectiongrpc.NewServerReflectionClient(p.conn).ServerReflectionInfo(p.ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	answer := answerTo(p.t, stream, req)
	if err := stream.CloseSend(); err != nil {
		p.t.Error(err)
	}
	return answer
}

// services returns the names of the services on the port.
func (p streamPort) services() []string {
	p.t.Helper()
	var names []string
	for _, service := range p.reflect(&reflectiongrpc.ServerReflectionRequest{
		MessageRequest: &reflectiongrpc.ServerReflectionRequest_ListServices{},
	}).GetListServicesResponse().GetService() {
		names = append(names, service.GetName())
	}
	slices.Sort(names)
	return names
}

// describe returns a service with its messages, from nothing but what the port says.
func (p streamPort) describe(service string) protoreflect.ServiceDescriptor {
	p.t.Helper()
	answer := p.reflect(&reflectiongrpc.ServerReflectionRequest{
		MessageRequest: &reflectiongrpc.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: service},
	})
	set := &descriptorpb.FileDescriptorSet{}
	for _, data := range answer.GetFileDescriptorResponse().GetFileDescriptorProto() {
		file := &descriptorpb.FileDescriptorProto{}
		if err := proto.Unmarshal(data, file); err != nil {
			p.t.Fatal(err)
		}
		set.File = append(set.File, file)
	}
	files, err := protodesc.NewFiles(set)
	if err != nil {
		p.t.Fatalf("the files of %s do not fit together: %v", service, err)
	}
	found, err := files.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		p.t.Fatalf("%s: %v (the port answers %v)", service, err, answer)
	}
	return found.(protoreflect.ServiceDescriptor)
}

// TestTheStreamPortsAnswerAnybody: a probe, a load balancer and a tool that knows no
// protocol of codeq get their answers on both ports, in plaintext and with TLS.
func TestTheStreamPortsAnswerAnybody(t *testing.T) {
	for name, secure := range map[string]bool{"in plaintext": false, "with TLS": true} {
		t.Run(name, func(t *testing.T) {
			creds := insecure.NewCredentials()
			s := newBindingSuiteWith(t, func(cfg *config.Config) {
				if !secure {
					return
				}
				ca := pki.NewCA(t, "ca")
				files := pki.Write(t, t.TempDir(), ca.Issue(t, "node"))
				block := config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key}
				cfg.TLS.WorkerStream, cfg.TLS.ProducerStream = block, block
				creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool(), ServerName: "localhost"})
			})
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			ports := []streamPort{workerPort(ctx, t, s.workerAddr, creds), producerPort(ctx, t, s.prodAddr, creds)}
			var watches []healthgrpc.Health_WatchClient
			for _, port := range ports {
				port.answersAnybody()
				for _, service := range []string{"", port.v1} {
					watches = append(watches, port.watch(service))
					port.told(watches[len(watches)-1], serving)
				}
			}
			s.app.Readiness.SetDraining(true)
			for i, stream := range watches {
				ports[i/2].told(stream, notServing)
			}
		})
	}
}

func (p streamPort) answersAnybody() {
	p.t.Helper()
	for _, service := range []string{"", p.v1, p.old} {
		p.becomes(service, serving)
	}
	if _, err := p.health("codeq.v1.Nothing"); status.Code(err) != codes.NotFound {
		p.t.Errorf("the health of a service that is not there: %v, want NOT_FOUND", err)
	}
	want := []string{p.v1, p.old, "grpc.health.v1.Health", "grpc.reflection.v1.ServerReflection", "grpc.reflection.v1alpha.ServerReflection"}
	slices.Sort(want)
	if got := p.services(); !slices.Equal(got, want) {
		p.t.Errorf("the port has the services %q, want %q", got, want)
	}
	for _, service := range []string{p.v1, p.old} {
		stream := p.describe(service).Methods().ByName("Stream")
		if stream == nil || stream.Input().Fields().ByName("hello") == nil {
			p.t.Errorf("%s has no method Stream that takes a hello: %v", service, stream)
		}
	}
}

// TestAServerStopsWhileItsHealthIsWatched: a load balancer watches for as long as the
// server runs, and must not make the stop wait until its time is up.
func TestAServerStopsWhileItsHealthIsWatched(t *testing.T) {
	s := newBindingSuite(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	ports := []streamPort{workerPort(ctx, t, s.workerAddr, insecure.NewCredentials()), producerPort(ctx, t, s.prodAddr, insecure.NewCredentials())}
	streams := make([]healthgrpc.Health_WatchClient, len(ports))
	for i, port := range ports {
		streams[i] = port.watch("")
		port.told(streams[i], serving)
	}
	shutdown := s.app.TracingShutdown
	s.app.TracingShutdown = func(context.Context) error { return nil } // the suite calls it once more
	if err := shutdown(ctx); err != nil || ctx.Err() != nil {
		t.Errorf("the server stopped with %v, and its time is up: %v", err, ctx.Err())
	}
	for i, port := range ports {
		var last *healthgrpc.HealthCheckResponse
		got, err := streams[i].Recv()
		for ; err == nil; got, err = streams[i].Recv() {
			last = got
		}
		if status.Code(err) != codes.Unavailable || last.GetStatus() != notServing {
			t.Errorf("the Watch of %s ends with %v after %v, want UNAVAILABLE after NOT_SERVING", port.v1, err, last)
		}
	}
}
