package leaderforward

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// streamed is what a client has got when it begins to read the body.
type streamed struct {
	status int
	header http.Header
	body   io.ReadCloser
}

// streamThroughFollower asks a follower for a route whose leader answers with
// answer, over a real connection: the relay reaches down to it.
func streamThroughFollower(t *testing.T, forward, idle time.Duration, answer http.HandlerFunc) streamed {
	t.Helper()
	leader := newLeader(t, answer)
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	f.timeout = forward
	node := httptest.NewServer(engine(f.Stream(idle), nil))
	t.Cleanup(node.Close)
	resp, err := http.Post(node.URL+testRoute, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return streamed{status: resp.StatusCode, header: resp.Header, body: resp.Body}
}

// pieces writes n pieces and lets pause pass before each of them.
func pieces(w http.ResponseWriter, n int, piece []byte, pause time.Duration) {
	for range n {
		<-time.After(pause)
		_, _ = w.Write(piece)
		_ = http.NewResponseController(w).Flush()
	}
}

func TestAStreamMayTakeLongerThanAForward(t *testing.T) {
	const forward = 500 * time.Millisecond
	piece := bytes.Repeat([]byte("x"), 1000)
	start := time.Now()
	resp := streamThroughFollower(t, forward, wait.DefaultTimeout, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-tar")
		pieces(w, 10, piece, forward/5)
	})
	body, err := io.ReadAll(resp.body)
	if err != nil || resp.status != http.StatusOK || resp.header.Get("Content-Type") != "application/x-tar" || !bytes.Equal(body, bytes.Repeat(piece, 10)) {
		t.Fatalf("status %d, %d bytes, %v", resp.status, len(body), err)
	}
	if took := time.Since(start); took < forward {
		t.Fatalf("the answer took %s, which proves nothing", took)
	}
}

func TestABrokenStreamDoesNotLookWhole(t *testing.T) {
	half := bytes.Repeat([]byte("x"), 100_000) // more than a server holds back
	for name, answer := range map[string]http.HandlerFunc{
		"the leader is gone": func(w http.ResponseWriter, _ *http.Request) {
			pieces(w, 1, half, 0)
			panic(http.ErrAbortHandler)
		},
		"the leader pauses": func(w http.ResponseWriter, r *http.Request) {
			pieces(w, 1, half, 0)
			<-r.Context().Done()
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := forwardCount(t, testRoute, resultError)
			resp := streamThroughFollower(t, wait.DefaultTimeout, 100*time.Millisecond, answer)
			if body, err := io.ReadAll(resp.body); !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(body, half) {
				t.Fatalf("the client read %d bytes and %v", len(body), err)
			}
			wait.Until(t, wait.DefaultTimeout, "the forward on the metric", func() bool {
				return forwardCount(t, testRoute, resultError)-before == 1
			})
		})
	}
}

// Nobody holds the answer for a client that has stopped reading, and the leader
// learns of it.
func TestAStreamEndsWithItsClient(t *testing.T) {
	piece := make([]byte, 1<<20)
	ended := make(chan int64, 1)
	endless := func(w http.ResponseWriter, r *http.Request) {
		written := int64(0)
		for r.Context().Err() == nil {
			n, err := w.Write(piece)
			written += int64(n)
			if err != nil {
				break
			}
		}
		ended <- written
	}
	for name, client := range map[string]func(streamed){
		"that leaves":        func(resp streamed) { _ = resp.body.Close() },
		"that stops reading": func(streamed) {},
	} {
		t.Run(name, func(t *testing.T) {
			resp := streamThroughFollower(t, wait.DefaultTimeout, 200*time.Millisecond, endless)
			if _, err := io.ReadFull(resp.body, make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			client(resp)
			select {
			case written := <-ended:
				// What the sockets on the way take.
				if written > 64<<20 {
					t.Fatalf("the leader sent %d MiB to a client that reads nothing", written>>20)
				}
			case <-time.After(wait.DefaultTimeout):
				t.Fatal("the leader goes on sending")
			}
		})
	}
}

func TestAStreamRouteAnswersFailuresLikeTheOthers(t *testing.T) {
	refusal := errorBody(domain.ErrBackupInProgress)
	resp := streamThroughFollower(t, wait.DefaultTimeout, wait.DefaultTimeout, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(refusal))
	})
	if body, err := io.ReadAll(resp.body); err != nil || resp.status != http.StatusConflict || string(body) != refusal {
		t.Fatalf("%d %s, %v", resp.status, body, err)
	}
	resp = streamThroughFollower(t, 100*time.Millisecond, wait.DefaultTimeout, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	if body, err := io.ReadAll(resp.body); err != nil || resp.status != http.StatusGatewayTimeout || string(body) != errorBody(domain.ErrLeaderForwardTimeout) {
		t.Fatalf("a leader that does not begin: %d %s, %v", resp.status, body, err)
	}
}
