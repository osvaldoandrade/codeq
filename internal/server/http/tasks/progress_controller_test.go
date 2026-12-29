package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const progressSubject = "worker-1"

// progressScheduler records ReportProgress calls and answers with err.
type progressScheduler struct {
	taskScheduler
	reportErr error
	reports   []json.RawMessage
	workers   []string
}

func (s *progressScheduler) ReportProgress(_ context.Context, _, workerID, _ string, progress json.RawMessage) (bool, error) {
	s.reports = append(s.reports, progress)
	s.workers = append(s.workers, workerID)
	return s.cancelRequested, s.reportErr
}

func postProgress(t *testing.T, svc *progressScheduler, body string, withClaims bool) (int, string) {
	t.Helper()
	c, rec := newTestContext(t, bytes.NewBufferString(body))
	if withClaims {
		setWorkerClaims(c, progressSubject, []string{"*"})
	}
	NewProgressController(svc).Handle(c)
	return rec.Code, rec.Body.String()
}

// stringProgressBody returns a body whose progress is a JSON string of n
// bytes in total (quotes included).
func stringProgressBody(n int) string {
	return `{"progress":"` + strings.Repeat("x", n-2) + `"}`
}

func TestProgressControllerStoresCompactedValue(t *testing.T) {
	svc := &progressScheduler{}
	status, body := postProgress(t, svc, "{\"progress\": { \"done\" : 3,\n \"total\": 10 } }", true)
	if status != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("status %d body %s", status, body)
	}
	if len(svc.reports) != 1 || string(svc.reports[0]) != `{"done":3,"total":10}` || svc.workers[0] != progressSubject {
		t.Fatalf("reports %q workers %v", svc.reports, svc.workers)
	}
}

func TestProgressControllerMapsRepositoryErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		want   *domain.Error
		status int
	}{
		{domain.ErrTaskNotFound, domain.ErrTaskNotFound, http.StatusNotFound},
		{domain.ErrTaskNotInProgress, domain.ErrTaskNotInProgress, http.StatusConflict},
		{domain.ErrNotLeaseOwner, domain.ErrNotLeaseOwner, http.StatusForbidden},
		{errors.New("disk on fire"), domain.ErrInternal, http.StatusInternalServerError},
	} {
		svc := &progressScheduler{reportErr: tc.err}
		status, body := postProgress(t, svc, `{"progress":1}`, true)
		if status != tc.status || !strings.Contains(body, `"error":"`+tc.want.Code+`"`) || strings.Contains(body, "fire") {
			t.Fatalf("%v: status %d body %s, want %d %s", tc.err, status, body, tc.status, tc.want.Code)
		}
	}
}

func TestProgressControllerRejectsInvalidBodies(t *testing.T) {
	cases := map[string]string{
		"unknown field":    `{"progress":1,"extra":true}`,
		"missing progress": `{}`,
		"null progress":    `{"progress":null}`,
		"two objects":      `{"progress":1}{"progress":2}`,
		"trailing garbage": `{"progress":1} x`,
		"invalid json":     `{"progress":}`,
		"not an object":    `[1]`,
		"empty body":       ``,
	}
	for name, body := range cases {
		svc := &progressScheduler{}
		status, resp := postProgress(t, svc, body, true)
		if status != http.StatusBadRequest || !strings.Contains(resp, `"error":"invalid_request"`) || len(svc.reports) != 0 {
			t.Fatalf("%s: status %d body %s reports %d", name, status, resp, len(svc.reports))
		}
	}
}

func TestProgressControllerSizeLimit(t *testing.T) {
	svc := &progressScheduler{}
	if status, body := postProgress(t, svc, stringProgressBody(coretask.MaxProgress), true); status != http.StatusOK {
		t.Fatalf("value at the limit: status %d body %s", status, body)
	}
	for name, body := range map[string]string{
		"value over the limit":   stringProgressBody(coretask.MaxProgress + 1),
		"body over the read cap": stringProgressBody(maxProgressRequestBytes + 1),
	} {
		status, resp := postProgress(t, svc, body, true)
		if status != http.StatusRequestEntityTooLarge || !strings.Contains(resp, `"error":"payload_too_large"`) {
			t.Fatalf("%s: status %d body %s", name, status, resp)
		}
	}
	// The limit applies after compaction: whitespace does not count.
	padded := `{"progress":[` + strings.Repeat(" ", coretask.MaxProgress) + `1]}`
	if status, body := postProgress(t, svc, padded, true); status != http.StatusOK {
		t.Fatalf("padded small value: status %d body %s", status, body)
	}
	if len(svc.reports) != 2 || string(svc.reports[1]) != `[1]` {
		t.Fatalf("reports %d last %q", len(svc.reports), svc.reports[len(svc.reports)-1])
	}
}

func TestProgressControllerRequiresWorkerClaims(t *testing.T) {
	svc := &progressScheduler{}
	if status, _ := postProgress(t, svc, `{"progress":1}`, false); status != http.StatusUnauthorized || len(svc.reports) != 0 {
		t.Fatalf("status %d reports %d", status, len(svc.reports))
	}
}

func TestProgressControllerBindingOwnership(t *testing.T) {
	for name, tc := range map[string]struct {
		owned bool
		want  int
	}{"owner": {true, http.StatusOK}, "other pod": {false, http.StatusForbidden}} {
		task := ownTask("t")
		if !tc.owned {
			task.WorkerID = "other-pod"
		}
		svc := &progressScheduler{taskScheduler: taskScheduler{task: task}}
		c, rec := newTestContext(t, bytes.NewBufferString(`{"progress":{"pct":50}}`))
		withScope(c, subscribeScope())
		setWorkerClaims(c, testSubject, []string{topicA})
		NewProgressController(svc).Handle(c)
		if rec.Code != tc.want || tc.owned != (len(svc.reports) == 1) {
			t.Fatalf("%s: status %d reports %d", name, rec.Code, len(svc.reports))
		}
		if !tc.owned && !bodyHasError(t, rec, domain.ErrNotLeaseOwner.Code) {
			t.Fatalf("%s: body %s", name, rec.Body.String())
		}
	}
}
