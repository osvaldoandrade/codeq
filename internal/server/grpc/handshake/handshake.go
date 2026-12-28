// Package handshake receives the first message of a gRPC stream, in which the
// client says who it is.
package handshake

import (
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
)

// Timeout is how long a stream waits for its first message.
const Timeout = 10 * time.Second

// First returns the first message that recv, the Recv of a stream, gets. It waits
// for Timeout, or until call tells the stream to end, and then returns the error
// that the stream has to end with. A Recv can only be ended together with its
// stream, so this one runs in a goroutine of its own, which is gone when the
// handler of the stream has returned.
func First[M any](recv func() (M, error), call *drain.Call) (M, error) {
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
	var none M
	select {
	case got := <-first:
		return got.message, got.err
	case <-call.Given():
		return none, drain.ErrEnded
	case <-timeout.C:
		// No refusal: its code would tell the client not to repeat a Hello that can
		// succeed on the next stream.
		return none, status.Errorf(codes.DeadlineExceeded, "the first message, Hello, did not come within %s", Timeout)
	}
}
