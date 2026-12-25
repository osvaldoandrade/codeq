package download

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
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
			body := serve(t, http2, func(w http.ResponseWriter, _ *http.Request) {
				out := NewWriter(w, idle)
				for range 40 {
					if _, err := out.Write(piece); err != nil {
						t.Errorf("Write: %v", err)
						return
					}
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
			serve(t, http2, func(w http.ResponseWriter, _ *http.Request) {
				out, piece := NewWriter(w, 100*time.Millisecond), make([]byte, 64<<10)
				for {
					if _, err := out.Write(piece); err != nil {
						failed <- err
						return
					}
				}
			})
			select {
			case err := <-failed:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("Write = %v", err)
				}
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the server goes on writing")
			}
		})
	}
}

func TestABrokenBodyHasNoEnd(t *testing.T) {
	half := bytes.Repeat([]byte("x"), 100_000)
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			body := serve(t, http2, func(w http.ResponseWriter, _ *http.Request) {
				out := NewWriter(w, wait.DefaultTimeout)
				if _, err := out.Write(half); err != nil {
					t.Errorf("Write: %v", err)
				}
				out.Break()
			})
			if got, err := io.ReadAll(body); err == nil || len(got) > len(half) {
				t.Fatalf("the client read %d bytes and saw the end", len(got))
			}
		})
	}
}

func TestAnAnswerThatCannotBeBoundedIsNotBegun(t *testing.T) {
	recorder := httptest.NewRecorder() // it has no deadlines
	if _, err := NewWriter(recorder, time.Minute).Write([]byte("x")); !errors.Is(err, http.ErrNotSupported) || recorder.Body.Len() != 0 {
		t.Fatalf("Write = %v, and %d bytes are out", err, recorder.Body.Len())
	}
}
