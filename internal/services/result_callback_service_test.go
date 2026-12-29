package services

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestNewResultCallbackServiceDefaults(t *testing.T) {
	tests := []struct {
		name             string
		maxAttempts      int
		baseDelaySeconds int
		maxDelaySeconds  int
	}{
		{"zero maxAttempts", 0, 2, 60},
		{"negative maxAttempts", -1, 2, 60},
		{"zero baseDelay", 5, 0, 60},
		{"zero maxDelay", 5, 2, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewResultCallbackService(slog.Default(), "secret", tt.maxAttempts, tt.baseDelaySeconds, tt.maxDelaySeconds, nil, ratelimit.Bucket{}, nil).(*resultCallbackService)
			if svc.maxAttempts != 5 || svc.baseDelay != 2*time.Second || svc.maxDelay != time.Minute {
				t.Fatalf("%d attempts with pauses from %s to %s, want 5 from 2s to 1m", svc.maxAttempts, svc.baseDelay, svc.maxDelay)
			}
		})
	}
}

// refusing answers every request with 503 and counts them.
type refusing struct{ requests int }

func (r *refusing) RoundTrip(*http.Request) (*http.Response, error) {
	r.requests++
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
}

// TestACallbackInMemoryHasFiveAttempts: with the default settings a callback in the
// outbox has a day to arrive. One that a restart loses is given up as fast as
// before there was an outbox.
func TestACallbackInMemoryHasFiveAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := config.LoadConfigOptional("")
		if err != nil {
			t.Fatal(err)
		}
		receiver := &refusing{}
		svc := NewResultCallbackService(slog.New(slog.DiscardHandler), "", cfg.ResultWebhookMaxAttempts,
			cfg.ResultWebhookBaseBackoffSeconds, cfg.ResultWebhookMaxBackoffSeconds, nil, ratelimit.Bucket{}, &http.Client{Transport: receiver})
		svc.Send(t.Context(), domain.Task{ID: "t-1", Webhook: "https://receiver.example/ended"}, domain.ResultRecord{TaskID: "t-1"})
		time.Sleep(30 * time.Second)
		synctest.Wait()
		early := receiver.requests
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if early != 5 || receiver.requests != 5 {
			t.Fatalf("%d attempts in half a minute and %d in a day, want 5", early, receiver.requests)
		}
	})
}

func TestResultCallbackServiceSendNoWebhook(t *testing.T) {
	svc := NewResultCallbackService(slog.Default(), "secret", 3, 1, 10, nil, ratelimit.Bucket{}, nil)

	task := domain.Task{
		ID:      "task-123",
		Command: domain.CmdGenerateMaster,
		Webhook: "", // No webhook
	}

	result := map[string]any{"output": "success"}
	rec := domain.ResultRecord{
		TaskID:      "task-123",
		Status:      domain.StatusCompleted,
		Result:      result,
		CompletedAt: time.Now().UTC(),
	}

	// Should not panic or error
	svc.Send(context.Background(), task, rec)
}

// TestResultCallbackServiceSendWithWebhook: the webhook of a task gets its
// result, signed. The receiver is local and accepts it, so nothing is left to
// retry: the retries of a refused callback go on after the test, and put their
// spans among those that a later test records.
func TestResultCallbackServiceSendWithWebhook(t *testing.T) {
	type callback struct {
		TaskID, Status string
		signed         bool
	}
	calls := make(chan callback, 3)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got := callback{signed: r.Header.Get("X-CodeQ-Signature") != ""}
		_ = json.NewDecoder(r.Body).Decode(&got)
		calls <- got
	}))
	defer hook.Close()
	svc := NewResultCallbackService(slog.Default(), "secret", 3, 1, 10, nil, ratelimit.Bucket{}, hook.Client())

	task := domain.Task{
		ID:      "task-123",
		Command: domain.CmdGenerateMaster,
		Webhook: hook.URL,
	}

	result := map[string]any{"output": "success"}
	rec := domain.ResultRecord{
		TaskID:      "task-123",
		Status:      domain.StatusCompleted,
		Result:      result,
		CompletedAt: time.Now().UTC(),
	}

	svc.Send(context.Background(), task, rec)

	select {
	case got := <-calls:
		if want := (callback{"task-123", string(domain.StatusCompleted), true}); got != want {
			t.Fatalf("callback %+v, want %+v", got, want)
		}
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("no callback")
	}
}

func TestResultCallbackServiceBackoffDelay(t *testing.T) {
	svc := NewResultCallbackService(slog.Default(), "secret", 5, 2, 10, nil, ratelimit.Bucket{}, nil).(*resultCallbackService)

	tests := []struct {
		name    string
		attempt int
		wantMin time.Duration
		wantMax time.Duration
	}{
		{"attempt 1", 1, 2 * time.Second, 2 * time.Second},
		{"attempt 2", 2, 4 * time.Second, 4 * time.Second},
		{"attempt 3", 3, 8 * time.Second, 8 * time.Second},
		{"attempt 4", 4, 10 * time.Second, 10 * time.Second}, // Capped at max
		{"attempt 5", 5, 10 * time.Second, 10 * time.Second}, // Capped at max
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := svc.backoffDelay(tt.attempt)
			if got < tt.wantMin || got > tt.wantMax {
				t.Errorf("backoffDelay(%d) = %v, want between %v and %v", tt.attempt, got, tt.wantMin, tt.wantMax)
			}
		})
	}
}
