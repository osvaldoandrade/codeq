package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0016 through the production server: a claim whose worker went away
// before the answer reached it is taken back (#765).

// interruptedClaims is the scheduler of the server with a worker that hangs up
// at the worst moment. Once tasks have been claimed for it, and before the
// server can answer, it runs hangUp and waits until the server has noticed.
type interruptedClaims struct {
	services.SchedulerService
	tasks  int // how many claimed tasks to hang up after
	hangUp context.CancelFunc
}

func (s *interruptedClaims) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	task, ok, err := s.SchedulerService.ClaimTask(ctx, workerID, commands, leaseSeconds, waitSeconds, tenantID)
	if ok {
		s.lose(ctx, 1)
	}
	return task, ok, err
}

func (s *interruptedClaims) ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds, count int, tenantID string) ([]*domain.Task, error) {
	tasks, err := s.SchedulerService.ClaimManyTasks(ctx, workerID, commands, leaseSeconds, waitSeconds, count, tenantID)
	s.lose(ctx, len(tasks))
	return tasks, err
}

func (s *interruptedClaims) AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error) {
	task, err := s.SchedulerService.AwaitTask(ctx, wait, workerID, commands, leaseSeconds, tenantID)
	if task != nil {
		s.lose(ctx, 1)
	}
	return task, err
}

func (s *interruptedClaims) AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds, count int, tenantID string) ([]*domain.Task, error) {
	tasks, err := s.SchedulerService.AwaitManyTasks(ctx, wait, workerID, commands, leaseSeconds, count, tenantID)
	s.lose(ctx, len(tasks))
	return tasks, err
}

func (s *interruptedClaims) lose(ctx context.Context, claimed int) {
	if s.hangUp == nil || claimed == 0 {
		return
	}
	if s.tasks -= claimed; s.tasks <= 0 {
		s.hangUp()
		s.hangUp = nil
		<-ctx.Done()
	}
}

// TestUndeliveredClaimsAreTakenBack: the tasks are claimable again long before
// their lease of 60 seconds ends, and none of them shows a delivery.
func TestUndeliveredClaimsAreTakenBack(t *testing.T) {
	claims := &interruptedClaims{}
	streams := freeAddr(t)
	s := newBindingSuiteWith(t, func(*config.Config) {}, func(app *Application) {
		claims.SchedulerService, app.Scheduler = app.Scheduler, claims
		cfg := *app.Config
		cfg.WorkerStreamAddr = streams
		srv, err := startWorkerStreamServer(&cfg, claims, app.Results, nil, app.WorkerValidator, app.ProducerValidator, worker.NewSessions(), nil, app.Readiness, nil, nil, app.Logger)
		if err != nil {
			t.Fatalf("worker stream: %v", err)
		}
		t.Cleanup(srv.srv.Stop)
	})
	wait.Listening(t, streams)
	conn := s.dialStreams(streams)
	t.Cleanup(func() { _ = conn.Close() })
	client := workerpb.NewWorkerStreamClient(conn)

	claimHTTP := func(path string, body map[string]any) func(*testing.T, context.Context) {
		return func(t *testing.T, ctx context.Context) {
			t.Helper()
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+staticWorkerTok)
			req.Header.Set("Content-Type", "application/json")
			resp, err := s.client.Do(req)
			if err == nil {
				answer, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				t.Fatalf("the worker was answered %d %s", resp.StatusCode, answer)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("claim: %v", err)
			}
		}
	}
	claimStream := func(command string, count int32) func(*testing.T, context.Context) {
		return func(t *testing.T, ctx context.Context) {
			t.Helper()
			stream, err := client.Stream(ctx)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			for _, ev := range []*workerpb.WorkerEvent{
				{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: staticWorkerTok}}},
				{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Commands: []string{command}, Count: count}}},
			} {
				if err := stream.Send(ev); err != nil {
					t.Fatalf("send: %v", err)
				}
			}
			for {
				ev, err := stream.Recv()
				if err != nil {
					return
				}
				if ev.GetHelloAck() == nil {
					t.Fatalf("the worker was sent %v", ev)
				}
			}
		}
	}
	for command, tc := range map[string]struct {
		tasks int
		claim func(*testing.T, context.Context)
	}{
		"lost-claim":        {1, claimHTTP(pathClaim, map[string]any{keyCommands: []string{"lost-claim"}})},
		"lost-long-poll":    {1, claimHTTP(pathClaim, map[string]any{keyCommands: []string{"lost-long-poll"}, "waitSeconds": 20})},
		"lost-batch":        {3, claimHTTP(pathClaim+"/batch", map[string]any{keyCommands: []string{"lost-batch"}, "count": 3})},
		"lost-batch-wait":   {3, claimHTTP(pathClaim+"/batch", map[string]any{keyCommands: []string{"lost-batch-wait"}, "count": 3, "waitSeconds": 20})},
		"lost-stream":       {1, claimStream("lost-stream", 1)},
		"lost-stream-batch": {3, claimStream("lost-stream-batch", 3)},
	} {
		t.Run(command, func(t *testing.T) {
			s.t = t
			ids := make([]string, tc.tasks)
			for i := range ids {
				ids[i] = s.accountedTask(command, map[string]any{keyMaxAttempts: 1})
			}
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			claims.tasks, claims.hangUp = tc.tasks, hangUp
			tc.claim(t, ctx)

			wait.Until(t, wait.DefaultTimeout, "every task of "+command+" to be claimable again", func() bool {
				return s.readyDepth(staticProducerTok, command) == float64(tc.tasks)
			})
			for _, id := range ids {
				s.expectCounters(s.read(id), 0, 1, "task taken back")
			}
			// Every task has its one delivery left.
			for range ids {
				again := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
				s.expect(again, http.StatusOK, "", "claim after the lost one")
				s.expectCounters(again.body, 1, 1, "task claimed again")
			}
		})
	}
}
