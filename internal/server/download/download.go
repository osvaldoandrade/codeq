// Package download sends the body of a response that takes as long as its
// client needs to read it.
package download

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"time"
)

// Idle is how long a client may go without reading anything. A client that is
// only slow reads something in that time.
const Idle = time.Minute

// Send lets write send the body of w. The client may pause for idle: a write to
// out fails when the client has not made room for it within that time, so each
// should be small. When ctx ends the body does too, also in the middle of a write.
//
// After an error the client sees that the body is not whole. The status is long
// sent, so the only way to say it is to end the connection, or the stream of
// HTTP/2, before the end of the body. The handler returns after it.
func Send(ctx context.Context, w http.ResponseWriter, idle time.Duration, write func(out io.Writer) error) error {
	out := &writer{ctx: ctx, w: w, conn: http.NewResponseController(w), idle: idle}
	done := make(chan struct{})
	release := context.AfterFunc(ctx, func() {
		defer close(done)
		out.breakOff()
	})
	defer func() {
		// Nobody may use w after the handler has returned: the connection is for the
		// next request then, and a stream of HTTP/2 is gone.
		if !release() {
			<-done
		}
	}()
	err := write(out)
	if err != nil {
		out.breakOff()
	}
	return err
}

type writer struct {
	ctx  context.Context
	w    http.ResponseWriter
	conn *http.ResponseController
	idle time.Duration
}

func (w *writer) Write(p []byte) (int, error) {
	if err := w.conn.SetWriteDeadline(time.Now().Add(w.idle)); err != nil {
		return 0, err
	}
	// Behind the deadline, which may have replaced the one of breakOff.
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.w.Write(p)
	// A client that has read something wakes this goroutine on the thread that waits
	// for the network. While that one goes on with the next piece, nobody looks for
	// other requests, for up to 10 ms. The yield wakes a thread that does.
	runtime.Gosched()
	return n, err
}

// breakOff keeps everything back that is written from now on, the end of the body
// included, and fails a write that waits for the client.
func (w *writer) breakOff() { _ = w.conn.SetWriteDeadline(time.Unix(1, 0)) }
