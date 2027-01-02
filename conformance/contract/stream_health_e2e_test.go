package contract

import (
	"context"
	"crypto/tls"
	"net/http"
	"slices"
	"syscall"
	"testing"
	"time"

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

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// describe returns a service with its messages, from nothing but what the port says.
func describe(p suite.StreamPort, service string) protoreflect.ServiceDescriptor {
	p.T.Helper()
	answer := p.Reflect(&reflectiongrpc.ServerReflectionRequest{
		MessageRequest: &reflectiongrpc.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: service},
	})
	set := &descriptorpb.FileDescriptorSet{}
	for _, data := range answer.GetFileDescriptorResponse().GetFileDescriptorProto() {
		file := &descriptorpb.FileDescriptorProto{}
		if err := proto.Unmarshal(data, file); err != nil {
			p.T.Fatal(err)
		}
		set.File = append(set.File, file)
	}
	files, err := protodesc.NewFiles(set)
	if err != nil {
		p.T.Fatalf("the files of %s do not fit together: %v", service, err)
	}
	found, err := files.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		p.T.Fatalf("%s: %v (the port answers %v)", service, err, answer)
	}
	return found.(protoreflect.ServiceDescriptor)
}

// TestTheStreamPortsAnswerAnybody: a probe, a load balancer and a tool that knows no
// protocol of codeq get their answers on both ports, in plaintext and with TLS.
func TestTheStreamPortsAnswerAnybody(t *testing.T) {
	t.Parallel()
	for name, secure := range map[string]bool{"in plaintext": false, "with TLS": true} {
		t.Run(name, func(t *testing.T) {
			creds := insecure.NewCredentials()
			s := suite.With(t, func(cfg *node.Settings) {
				if !secure {
					return
				}
				ca := pki.NewCA(t, "ca")
				files := pki.Write(t, t.TempDir(), ca.Issue(t, "node"))
				block := node.TLSListener{CertFile: files.Cert, KeyFile: files.Key}
				cfg.TLS.WorkerStream, cfg.TLS.ProducerStream = block, block
				creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool(), ServerName: "localhost"})
			})
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			ports := []suite.StreamPort{suite.WorkerPort(ctx, t, s.WorkerAddr, creds), suite.ProducerPort(ctx, t, s.ProdAddr, creds)}
			var watches []healthgrpc.Health_WatchClient
			for _, port := range ports {
				answersAnybody(port)
				for _, service := range []string{"", port.Service} {
					watches = append(watches, port.Watch(service))
					port.Told(watches[len(watches)-1], suite.Serving)
				}
			}
			s.Node.Send(syscall.SIGTERM)
			for i, stream := range watches {
				ports[i/2].Told(stream, suite.NotServing)
			}
		})
	}
}

func answersAnybody(p suite.StreamPort) {
	p.T.Helper()
	for _, service := range []string{"", p.Service} {
		p.Becomes(service, suite.Serving)
	}
	if _, err := p.Health("codeq.v1.Nothing"); status.Code(err) != codes.NotFound {
		p.T.Errorf("the health of a service that is not there: %v, want NOT_FOUND", err)
	}
	want := []string{p.Service, "grpc.health.v1.Health", "grpc.reflection.v1.ServerReflection", "grpc.reflection.v1alpha.ServerReflection"}
	slices.Sort(want)
	if got := p.Services(); !slices.Equal(got, want) {
		p.T.Errorf("the port has the services %q, want %q", got, want)
	}
	if stream := describe(p, p.Service).Methods().ByName("Stream"); stream == nil || stream.Input().Fields().ByName("hello") == nil {
		p.T.Errorf("%s has no method Stream that takes a hello: %v", p.Service, stream)
	}
}

// TestAServerStopsWhileItsHealthIsWatched: a load balancer watches for as long as the
// server runs, and must not make the stop wait until its time is up.
func TestAServerStopsWhileItsHealthIsWatched(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	ports := []suite.StreamPort{suite.WorkerPort(ctx, t, s.WorkerAddr, insecure.NewCredentials()), suite.ProducerPort(ctx, t, s.ProdAddr, insecure.NewCredentials())}
	streams := make([]healthgrpc.Health_WatchClient, len(ports))
	for i, port := range ports {
		streams[i] = port.Watch("")
		port.Told(streams[i], suite.Serving)
	}
	if s.Node.Stop(); ctx.Err() != nil {
		t.Errorf("the time of the server is up: %v", ctx.Err())
	}
	for i, port := range ports {
		var last *healthgrpc.HealthCheckResponse
		got, err := streams[i].Recv()
		for ; err == nil; got, err = streams[i].Recv() {
			last = got
		}
		if status.Code(err) != codes.Unavailable || last.GetStatus() != suite.NotServing {
			t.Errorf("the Watch of %s ends with %v after %v, want UNAVAILABLE after NOT_SERVING", port.Service, err, last)
		}
	}
}

// graceful is the grace period of a stop by default. A worker on a stream has the first half of
// it at least.
const graceful = 30 * time.Second

// TestAToolDoesNotHoldUpAStop: a tool like grpcurl keeps a stream of the reflection for as
// long as it runs, and no token is needed for one. The node does not wait for it as it
// waits for a worker, and ends the stream.
func TestAToolDoesNotHoldUpAStop(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ports := []suite.StreamPort{suite.WorkerPort(ctx, t, s.WorkerAddr, insecure.NewCredentials()), suite.ProducerPort(ctx, t, s.ProdAddr, insecure.NewCredentials())}
	tools := make([]reflectiongrpc.ServerReflection_ServerReflectionInfoClient, len(ports))
	for i, port := range ports {
		tools[i] = port.Reflection()
		suite.AnswerTo(t, tools[i], suite.ListServices())
	}

	began := time.Now()
	s.Node.Stop()
	if took := time.Since(began); took >= graceful/2 {
		t.Errorf("without a worker or a producer the stop took %s", took)
	}
	for i, port := range ports {
		if got, err := tools[i].Recv(); status.Code(err) != codes.Unavailable {
			t.Errorf("the reflection of %s goes on with %v, %v", port.Service, got, err)
		}
	}
}

// TestANodeThatStopsSaysSoFirst: its ports are not serving any more as soon as /readyz
// says it. The end of the streams is the next step:
// the worker leaves first, and the producer creates its tasks until then.
func TestANodeThatStopsSaysSoFirst(t *testing.T) {
	t.Parallel()
	const command = "health-first"
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	producer, worker := s.ProducerV1(ctx, s.ProducerToken("tenant-a")), s.WorkerV1(ctx, s.WorkerToken("tenant-a", "exporter"))
	ports := []suite.StreamPort{suite.WorkerPort(ctx, t, s.WorkerAddr, insecure.NewCredentials()), suite.ProducerPort(ctx, t, s.ProdAddr, insecure.NewCredentials())}
	watches := make([]healthgrpc.Health_WatchClient, len(ports))
	for i, port := range ports {
		watches[i] = port.Watch(port.Service)
		port.Told(watches[i], suite.Serving)
	}

	create := &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`{}`)}}}
	created := suite.AnswerTo(t, producer, create).GetCreateAck()
	task := suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}}).GetTask().GetTask()
	if task.GetId() == "" || task.GetId() != created.GetTaskId() {
		t.Fatalf("the producer got %v and the worker %v; want the streams to go on", created, task)
	}

	s.Node.Send(syscall.SIGTERM)
	wait.Until(t, suite.WakeupTimeout, "the node to say that it stops", func() bool { return !s.Node.Ready() })
	if ready := s.Call(http.MethodGet, "/readyz", "", nil); ready.Status != http.StatusServiceUnavailable {
		t.Errorf("/readyz answers %d", ready.Status)
	}
	for i, port := range ports {
		port.Told(watches[i], suite.NotServing)
	}
	if event := suite.HeardOn(t, worker); event.GetDrain() == nil {
		t.Errorf("the worker got %v, want Drain", event)
	}
	if event := suite.AnswerTo(t, producer, create); !event.GetCreateAck().GetOk() {
		t.Errorf("a create while the worker has its task is answered with %v", event)
	}
	result := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: task.GetId(), Status: string(domain.StatusCompleted)}}}
	if ack := suite.AnswerTo(t, worker, result).GetResultAck(); !ack.GetOk() {
		t.Errorf("the result is answered with %v", ack)
	}
	if err := worker.CloseSend(); err != nil {
		t.Error(err)
	}
	if event := suite.HeardOn(t, producer); event.GetDrain() == nil {
		t.Errorf("the producer got %v once the worker had left, want Drain", event)
	}
	if err := producer.CloseSend(); err != nil {
		t.Error(err)
	}
	if status := s.Node.Wait(); status != 0 {
		t.Errorf("the server ends with %d", status)
	}
	for i, stream := range watches {
		if got, err := stream.Recv(); status.Code(err) != codes.Unavailable {
			t.Errorf("the Watch of %s goes on with %v, %v", ports[i].Service, got, err)
		}
	}
}
