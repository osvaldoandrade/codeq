package server

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// TestTheNamesFromBeforeV090AreGone: a client that opens a stream by the name it had
// before v0.9.0 hears that there is no such service, and not that its token is wrong.
func TestTheNamesFromBeforeV090AreGone(t *testing.T) {
	s := newBindingSuite(t)
	ctx, stop := context.WithTimeout(t.Context(), wait.DefaultTimeout)
	defer stop()
	// Its first message has the same bytes in all four packages.
	hello := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: staticWorkerTok}}}
	for service, port := range map[string]*grpc.ClientConn{
		"workerpb.WorkerStream": s.workerStreams(), "producerpb.ProducerStream": s.producerStreams(),
	} {
		stream, err := port.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/"+service+"/Stream")
		if err != nil {
			t.Fatalf("open %s: %v", service, err)
		}
		_ = stream.SendMsg(hello) // io.EOF when the server has ended the stream already
		if end := status.Convert(stream.RecvMsg(&emptypb.Empty{})); end.Code() != codes.Unimplemented || !strings.Contains(end.Message(), service) {
			t.Errorf("a stream of %s ends with %v, want %s and the name of the service", service, end, codes.Unimplemented)
		}
	}
}
