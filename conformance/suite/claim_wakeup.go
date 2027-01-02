package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

const (
	// WakeupTimeout is for what happens at once on a machine that is not busy.
	WakeupTimeout = 20 * time.Second
	// WakeupFallback is the claimFallback of the storage adapter: how often a
	// waiting claim looks again although nothing happened.
	WakeupFallback = 5 * time.Second
)

// Call sends one request. It is safe to call from any goroutine.
func (s *Server) Call(t *testing.T, method, path string, body map[string]any) Answered {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, s.URL+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return Answered{}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ = io.ReadAll(resp.Body)
	out := Answered{Status: resp.StatusCode, Raw: string(raw)}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

// Post reports the status and the "id" of the answer. It is safe to call from
// any goroutine.
func (s *Server) Post(t *testing.T, path string, body map[string]any) (int, string) {
	t.Helper()
	r := s.Call(t, http.MethodPost, path, body)
	id, _ := r.Body["id"].(string)
	return r.Status, id
}

// Create creates a task with these fields and returns its ID.
func (s *Server) Create(t *testing.T, fields map[string]any) string {
	t.Helper()
	body := map[string]any{fieldCommand: fwdCommand, fieldPayload: map[string]any{"k": "v"}}
	for k, v := range fields {
		body[k] = v
	}
	status, id := s.Post(t, "/v1/codeq/tasks", body)
	if status != http.StatusAccepted || id == "" {
		t.Fatalf("create: status %d", status)
	}
	return id
}

// Delivery is a task a worker received, and when.
type Delivery struct {
	Status int
	ID     string
	At     time.Time
}

// LongPoll claims in the background, for fwdCommand unless commands are named,
// and returns once the claim is waiting.
func (s *Server) LongPoll(t *testing.T, seconds int, commands ...string) <-chan Delivery {
	t.Helper()
	if len(commands) == 0 {
		commands = []string{fwdCommand}
	}
	before := s.ClaimAttempts(t)
	got := make(chan Delivery, 1)
	go func() {
		status, id := s.Post(t, "/v1/codeq/tasks/claim", map[string]any{fieldCommands: commands, fieldLease: 60, "waitSeconds": seconds})
		got <- Delivery{status, id, time.Now()}
	}()
	s.WaitForIdleClaims(t, before, 1)
	return got
}

// WaitForIdleClaims waits until n claims that found nothing wait for a task.
// Each has looked twice by then: before it opened its waiter and after.
func (s *Server) WaitForIdleClaims(t *testing.T, before float64, n int) {
	t.Helper()
	wait.Until(t, WakeupTimeout, "the claims to wait", func() bool { return s.ClaimAttempts(t)-before >= float64(2*n) })
}

// WakeupStream is the stream of one worker.
type WakeupStream struct {
	workerv1.WorkerStream_StreamClient
	// events receives what the server sends. It is closed with the stream.
	Events chan *workerv1.ServerEvent
}

// OpenStream opens the stream of a worker, which has said hello.
func (s *Server) OpenStream(t *testing.T) *WakeupStream {
	t.Helper()
	conn, err := grpc.NewClient(s.StreamAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
	})
	client, err := workerv1.NewWorkerStreamClient(conn).Stream(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	stream := &WakeupStream{WorkerStream_StreamClient: client, Events: make(chan *workerv1.ServerEvent, 16)}
	go func() {
		defer close(stream.Events)
		for {
			ev, err := client.Recv()
			if err != nil {
				return
			}
			stream.Events <- ev
		}
	}()
	stream.Send(t, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "dev-token"}}})
	if ev := stream.Next(t, WakeupTimeout); ev.GetHelloAck() == nil {
		t.Fatalf("hello answered with %v", ev)
	}
	return stream
}

// Send sends an event of the worker.
func (s *WakeupStream) Send(t *testing.T, ev *workerv1.WorkerEvent) {
	t.Helper()
	if err := s.WorkerStream_StreamClient.Send(ev); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// Next returns the next event of the server, and fails the test if none comes in time.
func (s *WakeupStream) Next(t *testing.T, timeout time.Duration) *workerv1.ServerEvent {
	t.Helper()
	select {
	case ev, open := <-s.Events:
		if !open {
			t.Fatal("the stream ended")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("no event within %s", timeout)
	}
	return nil
}
