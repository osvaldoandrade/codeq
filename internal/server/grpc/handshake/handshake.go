// Package handshake receives the first message of a gRPC stream, in which the
// client says who it is.
package handshake

import (
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Timeout is how long a stream waits for its first message.
const Timeout = 10 * time.Second

// First returns the first message that recv, the Recv of a stream, gets. It waits
// for Timeout and then returns the status that the stream has to end with. A Recv
// can only be ended together with its stream, so this one runs in a goroutine of
// its own, which is gone when the handler of the stream has returned.
func First[M any](recv func() (M, error)) (M, error) {
	type received struct {
		message M
		err     error
	}
	first := make(chan received, 1) // room for one that comes too late
	go func() {
		message, err := recv()
		first <- received{message, err}
	}()
	timeout := time.NewTimer(Timeout)
	defer timeout.Stop()
	select {
	case got := <-first:
		return got.message, got.err
	case <-timeout.C:
		var none M
		return none, status.Errorf(codes.DeadlineExceeded, "the first message, Hello, did not come within %s", Timeout)
	}
}
