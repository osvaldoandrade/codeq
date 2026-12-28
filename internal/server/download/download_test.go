package download

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// serve answers a request with handle, over HTTP/1.1 or HTTP/2, and returns the
// body the client reads.
func serve(t *testing.T, http2 bool, handle http.HandlerFunc) io.Reader {
	t.Helper()
	server := httptest.NewUnstartedServer(handle)
	server.EnableHTTP2 = http2
	if http2 {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if (resp.ProtoMajor == 2) != http2 {
		t.Fatalf("answered over %s", resp.Proto)
	}
	return resp.Body
}

var protocols = map[string]bool{"HTTP/1.1": false, "HTTP/2": true}

func TestASlowClientGetsTheWholeBody(t *testing.T) {
	const idle = 400 * time.Millisecond
	piece := bytes.Repeat([]byte("x"), 1<<20)
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			body := serve(t, http2, func(w http.ResponseWriter, r *http.Request) {
				if err := Send(r.Context(), w, idle, func(out io.Writer) error {
					for range 40 {
						if _, err := out.Write(piece); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Errorf("Send: %v", err)
				}
			})
			start, got := time.Now(), 0
			for range 40 {
				<-time.After(idle / 20)
				n, err := io.ReadFull(body, make([]byte, len(piece)))
				if got += n; err != nil {
					t.Fatalf("after %d bytes: %v", got, err)
				}
			}
			if n, err := body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatalf("%d bytes and %v behind the end", n, err)
			}
			if took := time.Since(start); took < idle {
				t.Fatalf("read in %s, which proves nothing", took)
			}
		})
	}
}

func TestAClientThatStopsReadingLosesTheBody(t *testing.T) {
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			failed := make(chan error, 1)
			serve(t, http2, func(w http.ResponseWriter, r *http.Request) {
				failed <- Send(r.Context(), w, 100*time.Millisecond, func(out io.Writer) error {
					for piece := make([]byte, 64<<10); ; {
						if _, err := out.Write(piece); err != nil {
							return err
						}
					}
				})
			})
			select {
			case err := <-failed:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("Send = %v", err)
				}
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the server goes on writing")
			}
		})
	}
}

// The write has begun when the client has its first byte, and is more than the
// connection holds.
func TestTheEndOfTheContextReachesAWriteThatWaits(t *testing.T) {
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			ctx, end := context.WithCancel(t.Context())
			defer end()
			failed := make(chan error, 1)
			body := serve(t, http2, func(w http.ResponseWriter, _ *http.Request) {
				failed <- Send(ctx, w, time.Hour, func(out io.Writer) error {
					_, err := out.Write(make([]byte, 64<<20))
					if _, next := out.Write([]byte("x")); next == nil {
						t.Error("the write after it was taken")
					}
					return err
				})
			})
			if _, err := io.ReadFull(body, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			end()
			select {
			case err := <-failed:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("Send = %v", err)
				}
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the write still waits for the client")
			}
			if n, err := io.Copy(io.Discard, body); err == nil {
				t.Fatalf("the client read %d bytes more and saw the end", n)
			}
		})
	}
}

// slowConn is the connection of a response. It takes a second to set a deadline, and
// counts those it has set.
type slowConn struct {
	http.ResponseWriter
	set int
}

func (c *slowConn) SetWriteDeadline(time.Time) error {
	time.Sleep(time.Second)
	c.set++
	return nil
}

// The context of a request ends at the latest with its handler, and the connection may
// be in use for the next request then.
func TestTheConnectionIsLeftAloneAfterTheBody(t *testing.T) {
	for name, tc := range map[string]struct {
		during, after func(end context.CancelFunc)
		deadlines     int
	}{
		"the context ends after it":     {func(context.CancelFunc) {}, func(end context.CancelFunc) { end() }, 1},
		"the context ends at its end":   {func(end context.CancelFunc) { end() }, func(context.CancelFunc) {}, 2},
		"the context has ended earlier": {func(end context.CancelFunc) { end(); synctest.Wait() }, func(context.CancelFunc) {}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, end := context.WithCancel(t.Context())
				defer end()
				conn := &slowConn{ResponseWriter: httptest.NewRecorder()}
				if err := Send(ctx, conn, time.Minute, func(out io.Writer) error {
					_, err := out.Write([]byte("x"))
					tc.during(end)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				set := conn.set
				tc.after(end)
				time.Sleep(time.Minute) // of the clock in this test
				if set != tc.deadlines || conn.set != set {
					t.Fatalf("%d deadlines when Send returned and %d later, want %d", set, conn.set, tc.deadlines)
				}
			})
		})
	}
}

func TestABrokenBodyHasNoEnd(t *testing.T) {
	half := bytes.Repeat([]byte("x"), 100_000)
	broken := errors.New("the second half cannot be read")
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			body := serve(t, http2, func(w http.ResponseWriter, r *http.Request) {
				if err := Send(r.Context(), w, wait.DefaultTimeout, func(out io.Writer) error {
					_, err := out.Write(half)
					return errors.Join(err, broken)
				}); !errors.Is(err, broken) {
					t.Errorf("Send = %v", err)
				}
			})
			if got, err := io.ReadAll(body); err == nil || len(got) > len(half) {
				t.Fatalf("the client read %d bytes and saw the end", len(got))
			}
		})
	}
}

func TestAnAnswerThatCannotBeBoundedIsNotBegun(t *testing.T) {
	recorder := httptest.NewRecorder() // it has no deadlines
	err := Send(t.Context(), recorder, time.Minute, func(out io.Writer) error {
		_, err := out.Write([]byte("x"))
		return err
	})
	if !errors.Is(err, http.ErrNotSupported) || recorder.Body.Len() != 0 {
		t.Fatalf("Send = %v, and %d bytes are out", err, recorder.Body.Len())
	}
}
