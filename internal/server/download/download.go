// Package download sends the body of a response that takes as long as its
// client needs to read it.
package download

import (
	"net/http"
	"time"
)

// Idle is how long a client may go without reading anything. A client that is
// only slow reads something in that time.
const Idle = time.Minute

// Writer writes the body of a response.
type Writer struct {
	w    http.ResponseWriter
	conn *http.ResponseController
	idle time.Duration
}

// NewWriter returns a Writer for w whose client may pause for idle.
func NewWriter(w http.ResponseWriter, idle time.Duration) *Writer {
	return &Writer{w: w, conn: http.NewResponseController(w), idle: idle}
}

// Write sends p. It fails when the client has not made room for p within the
// time it may pause, so p should be small.
func (w *Writer) Write(p []byte) (int, error) {
	if err := w.conn.SetWriteDeadline(time.Now().Add(w.idle)); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

// Break makes the client see that the body is not whole. The status is long
// sent, so the only way to say it is to end the connection, or the stream of
// HTTP/2, before the end of the body. The handler returns after it.
func (w *Writer) Break() {
	// Nothing written from now on goes out, the end of the body included.
	_ = w.conn.SetWriteDeadline(time.Unix(1, 0))
}
