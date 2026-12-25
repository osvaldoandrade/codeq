// Package oldnames serves the streams under the names they had before v0.9.0,
// workerpb.WorkerStream and producerpb.ProducerStream, to the clients that still
// open them so.
//
// A gRPC call is the name of a method and the bytes of its messages. The packages
// codeq.worker.v1 and codeq.producer.v1 have every message and every field of the
// old ones under the same number. So the server reads and writes the messages of
// an old client with the types of v1, and nothing has to be translated. The test
// of this package holds the files to that: whatever is added to an old one has to
// be in v1 too.
//
// The release after v0.9.0 removes this package together with the two old ones.
package oldnames

import (
	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// Worker is the service workerpb.WorkerStream. open gets each stream.
func Worker(open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	return service(workerpb.File_workerpb_proto, open)
}

// Producer is the service producerpb.ProducerStream. open gets each stream.
func Producer(open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	return service(producerpb.File_producerpb_proto, open)
}

// service is the one service of file, with its one method.
func service(file protoreflect.FileDescriptor, open func(grpc.ServerStream) error) *grpc.ServiceDesc {
	streams := file.Services().Get(0)
	return &grpc.ServiceDesc{
		ServiceName: string(streams.FullName()),
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    string(streams.Methods().Get(0).Name()),
			Handler:       func(_ any, stream grpc.ServerStream) error { return open(stream) },
			ServerStreams: true,
			ClientStreams: true,
		}},
		Metadata: file.Path(),
	}
}
